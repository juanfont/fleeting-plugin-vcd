package vcd

import (
	"context"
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
		var complete bool
		var err error
		targets, complete, err = g.lookUpCreateTargets(ctx)
		if err != nil {
			return nil, err
		}
		g.lookups.targets = nil
		if complete {
			g.lookups.targets = targets
			g.lookups.fetchedAt = time.Now()
		}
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

// lookUpCreateTargets reads the targets from vCD. complete is false when the
// compute policy could not be read, so the result should not be reused.
func (g *InstanceGroup) lookUpCreateTargets(ctx context.Context) (targets *createTargets, complete bool, err error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, false, err
	}
	org, err := safeVCDCall(ctx, g, "GetOrgByName", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return nil, false, err
	}
	vdc, err := safeVCDCall(ctx, g, "GetVDCByName", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, true)
	})
	if err != nil {
		g.log.Error("vdc not found", "vdc", g.VirtualDatacenter)
		return nil, false, err
	}
	template, err := g.getVAppTemplate(ctx, org)
	if err != nil {
		g.log.Error("error getting vApp template", "error", err)
		return nil, false, err
	}
	g.log.Info("vApp template found", "vapp_template", template.VAppTemplate.Name)

	// The VDC was read just now; only its network needs another request.
	network, err := safeVCDCall(ctx, g, "GetOrgVdcNetworkByName", func() (*govcd.OrgVDCNetwork, error) {
		return vdc.GetOrgVdcNetworkByName(g.Network, false)
	})
	if err != nil {
		return nil, false, err
	}
	storageProfile, err := safeVCDCall(ctx, g, "FindStorageProfileReference", func() (types.Reference, error) {
		return vdc.FindStorageProfileReference(g.StorageProfile)
	})
	if err != nil {
		g.log.Error("error getting storage profile", "error", err)
		return nil, false, err
	}

	targets = &createTargets{vdc: vdc, template: template, network: network.OrgVDCNetwork, storageProfile: &storageProfile}
	// TODO(juan): If we have configured a compute policy, we should use it instead of the default one.
	policy := vdc.Vdc.DefaultComputePolicy
	if policy == nil {
		g.log.Warn("the VDC has no default compute policy, letting vCD choose")
		return targets, true, nil
	}
	computePolicy, err := safeVCDCall(ctx, g, "GetVdcComputePolicyById(computePolicy)", func() (*govcd.VdcComputePolicy, error) {
		return org.GetVdcComputePolicyById(policy.ID)
	})
	if err != nil {
		g.log.Warn("error getting default compute policy, letting vCD choose", "error", err)
		return targets, false, nil
	}
	targets.computePolicy = computePolicy.VdcComputePolicy
	return targets, true, nil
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
