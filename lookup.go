package vcd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
)

// lookupCacheTTL bounds how long creates may use a template that has been
// replaced in the catalog, or other settings changed in vCD.
const lookupCacheTTL = 30 * time.Minute

// createTargets holds what every create needs from vCD before it can start.
// Creates share it, so only vdc, which the SDK refreshes in place, is a copy.
type createTargets struct {
	vdc            *govcd.Vdc
	template       *govcd.VAppTemplate
	network        *types.OrgVDCNetwork
	storageProfile *types.Reference
	// computePolicy is nil when vCD should use its default.
	computePolicy *types.VdcComputePolicy
	size          vmSize
	templateVM    *templateVM
}

type lookupCache struct {
	mu        sync.Mutex
	targets   *createTargets
	fetchedAt time.Time
}

// getCreateTargets returns the targets found by a recent create, or looks them
// up. Creates that start together wait for one lookup.
func (g *InstanceGroup) getCreateTargets(ctx context.Context) (*createTargets, error) {
	g.lookups.mu.Lock()
	defer g.lookups.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets := g.lookups.targets
	if targets == nil || time.Since(g.lookups.fetchedAt) > lookupCacheTTL {
		var err error
		targets, err = g.lookUpCreateTargets(ctx)
		if err != nil {
			return nil, err
		}
		g.lookups.targets = targets
		g.lookups.fetchedAt = time.Now()
	}
	own := *targets
	vdc := *targets.vdc
	own.vdc = &vdc
	return &own, nil
}

// forgetCreateTargets makes the next create look everything up again, in case
// used was the reason a create failed. A newer lookup is kept.
func (g *InstanceGroup) forgetCreateTargets(used *createTargets) {
	g.lookups.mu.Lock()
	defer g.lookups.mu.Unlock()
	if used != nil && g.lookups.targets != nil && g.lookups.targets.template == used.template {
		g.lookups.targets = nil
	}
}

// lookUpCreateTargets reads the targets from vCD.
func (g *InstanceGroup) lookUpCreateTargets(ctx context.Context) (*createTargets, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}
	org, err := safeVCDCall(ctx, g, "GetOrgByName", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return nil, err
	}
	vdc, err := safeVCDCall(ctx, g, "GetVDCByName", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, true)
	})
	if err != nil {
		g.log.Error("vdc not found", "vdc", g.VirtualDatacenter)
		return nil, err
	}
	template, err := g.getVAppTemplate(ctx, org)
	if err != nil {
		g.log.Error("error getting vApp template", "error", err)
		return nil, err
	}
	g.log.Info("vApp template found", "vapp_template", template.VAppTemplate.Name)

	// The VDC was read just now; only its network needs another request.
	network, err := safeVCDCall(ctx, g, "GetOrgVdcNetworkByName", func() (*govcd.OrgVDCNetwork, error) {
		return vdc.GetOrgVdcNetworkByName(g.Network, false)
	})
	if err != nil {
		return nil, err
	}
	storageProfile, err := safeVCDCall(ctx, g, "FindStorageProfileReference", func() (types.Reference, error) {
		return vdc.FindStorageProfileReference(g.StorageProfile)
	})
	if err != nil {
		g.log.Error("error getting storage profile", "error", err)
		return nil, err
	}

	targets := &createTargets{vdc: vdc, template: template, network: network.OrgVDCNetwork, storageProfile: &storageProfile}
	targets.templateVM, err = g.readTemplateVM(ctx, client, template)
	if err != nil {
		return nil, err
	}
	targets.computePolicy, targets.size, err = g.getComputePolicy(ctx, client, vdc)
	if err != nil {
		g.log.Error("error getting compute policy", "error", err)
		return nil, err
	}
	return targets, nil
}

// vmSize is the CPU and memory a new VM must have. Zero cores means any.
type vmSize struct {
	cpus, coresPerSocket int
	memoryMB             int64
}

// getComputePolicy returns the policy to clone with and the size VMs get: the
// configured sizing policy, or the VDC's default policy and the configured size.
func (g *InstanceGroup) getComputePolicy(ctx context.Context, client *govcd.VCDClient, vdc *govcd.Vdc) (*types.VdcComputePolicy, vmSize, error) {
	if g.SizingPolicy != "" {
		return g.getSizingPolicy(ctx, client, vdc)
	}
	size := vmSize{cpus: g.CPUCount, coresPerSocket: g.CoresPerSocket, memoryMB: g.MemoryMB}
	ref := vdc.Vdc.DefaultComputePolicy
	if ref == nil {
		g.log.Warn("the VDC has no default compute policy, letting vCD choose")
		return nil, size, nil
	}
	return &types.VdcComputePolicy{ID: ref.ID, Name: ref.Name}, size, nil
}

func (g *InstanceGroup) getSizingPolicy(ctx context.Context, client *govcd.VCDClient, vdc *govcd.Vdc) (*types.VdcComputePolicy, vmSize, error) {
	policies, err := safeVCDCall(ctx, g, "GetAssignedComputePolicies", func() ([]*govcd.VdcComputePolicyV2, error) {
		return client.GetAllAssignedVdcComputePoliciesV2(vdc.Vdc.ID, nil)
	})
	if err != nil {
		return nil, vmSize{}, fmt.Errorf("listing sizing policies: %w", err)
	}
	var usable []string
	for _, p := range policies {
		policy := &p.VdcComputePolicyV2.VdcComputePolicy
		hasSize := policy.CPUCount != nil && policy.Memory != nil
		if policy.Name != g.SizingPolicy {
			if policy.IsSizingOnly && hasSize {
				usable = append(usable, policy.Name)
			}
			continue
		}
		if !policy.IsSizingOnly {
			return nil, vmSize{}, fmt.Errorf("policy %q is not a sizing policy", policy.Name)
		}
		if !hasSize {
			return nil, vmSize{}, fmt.Errorf("sizing policy %q does not set CPU and memory", policy.Name)
		}
		size := vmSize{cpus: *policy.CPUCount, memoryMB: int64(*policy.Memory)}
		if policy.CoresPerSocket != nil {
			size.coresPerSocket = *policy.CoresPerSocket
		}
		return policy, size, nil
	}
	sort.Strings(usable)
	return nil, vmSize{}, fmt.Errorf("sizing policy %q is not assigned to the virtual datacenter (available: %s)",
		g.SizingPolicy, strings.Join(usable, ", "))
}

func (g *InstanceGroup) getVAppTemplate(ctx context.Context, org *govcd.Org) (*govcd.VAppTemplate, error) {
	catalog, err := safeVCDCall(ctx, g, "GetCatalogByName", func() (*govcd.Catalog, error) {
		return org.GetCatalogByName(g.Catalog, true)
	})
	if err != nil {
		return nil, err
	}
	catalogItem, err := safeVCDCall(ctx, g, "GetCatalogItemByName", func() (*govcd.CatalogItem, error) {
		return catalog.GetCatalogItemByName(g.Template, false)
	})
	if err != nil {
		return nil, err
	}
	tmpl, err := safeVCDCall(ctx, g, "GetVAppTemplate", func() (govcd.VAppTemplate, error) {
		return catalogItem.GetVAppTemplate()
	})
	if err != nil {
		return nil, err
	}
	if tmpl.VAppTemplate.Status != 8 {
		return nil, errTemplateNotReady
	}
	return &tmpl, nil
}
