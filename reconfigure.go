package vcd

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
)

// reconfigureVMParams is the body of a reconfigureVm request. The SDK's own
// helper cannot send guest customization, and types.Vm puts it after the VM
// spec; vCD is known to accept the order used here.
type reconfigureVMParams struct {
	XMLName                   xml.Name                         `xml:"Vm"`
	Ovf                       string                           `xml:"xmlns:ovf,attr"`
	Xmlns                     string                           `xml:"xmlns,attr"`
	Name                      string                           `xml:"name,attr"`
	Description               string                           `xml:"Description,omitempty"`
	GuestCustomizationSection *types.GuestCustomizationSection `xml:"GuestCustomizationSection"`
	VmSpecSection             *types.VmSpecSection             `xml:"VmSpecSection"`
}

// reconfigureVM applies credentials, CPU, memory and disk size to a powered-off
// VM in a single vCD task. Separate changes cost a task of 14-21s each.
//
// A failed request or task is retried: failing here would discard a VM that has
// already been cloned.
func (g *InstanceGroup) reconfigureVM(ctx context.Context, client *govcd.VCDClient, vm *govcd.VM, size vmSize) error {
	var lastErr error
	attempt := func() error {
		if lastErr != nil {
			// The failed attempt may have been applied. Rebuild the request from
			// what the VM looks like now, so it only has changes still needed.
			if _, err := singleVCDCall(ctx, g, "Refresh VM(reconfigure retry)", func() (struct{}, error) {
				return struct{}{}, vm.Refresh()
			}, preserveVM(vm)); err != nil {
				if isEntityNotFoundError(err) {
					return backoff.Permanent(err)
				}
				return err
			}
		}
		lastErr = g.reconfigureVMOnce(ctx, client, vm, size)
		if isPermanentError(lastErr) && !isHeldByOtherTask(lastErr) {
			return backoff.Permanent(lastErr)
		}
		return lastErr
	}
	bo := backoff.NewExponentialBackOff(
		backoff.WithMaxElapsedTime(safeCallMaxElapsedTime),
		backoff.WithInitialInterval(safeCallInitialInterval),
	)
	err := backoff.RetryNotify(attempt, backoff.WithContext(bo, ctx), func(err error, wait time.Duration) {
		g.log.Warn("changing VM settings failed, retrying", "vm", vm.VM.Name, "error", err, "wait", wait)
	})
	if err != nil {
		if ctx.Err() != nil && lastErr != nil { // backoff reports only the context error
			return fmt.Errorf("reconfiguring VM: %w (last error: %w)", err, lastErr)
		}
		return fmt.Errorf("reconfiguring VM: %w", err)
	}

	return safeVCDCallVoid(ctx, g, "Refresh VM(reconfigure)", vm.Refresh, preserveVM(vm))
}

// isHeldByOtherTask reports whether vCD refused a change with the generic error it
// also gives while another task holds the entity. Other calls treat that error as
// final; a freshly cloned VM is worth retrying.
func isHeldByOtherTask(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unable to perform this action")
}

// reconfigureVMOnce sends one reconfigureVm request and waits for its task.
func (g *InstanceGroup) reconfigureVMOnce(ctx context.Context, client *govcd.VCDClient, vm *govcd.VM, size vmSize) error {
	// Holds the password: never log it.
	params, err := g.buildReconfigure(vm, size)
	if err != nil {
		return backoff.Permanent(err)
	}
	task, err := singleVCDCall(ctx, g, "ReconfigureVM", func() (govcd.Task, error) {
		return client.Client.ExecuteTaskRequestWithApiVersion(vm.VM.HREF+"/action/reconfigureVm",
			http.MethodPost, types.MimeVM, "error reconfiguring VM: %s", params,
			// The spec's Firmware field needs API 37.1.
			client.Client.GetSpecificApiVersionOnCondition(">=37.1", "37.1"))
	})
	var permanent *backoff.PermanentError
	if isHeldByOtherTask(err) && errors.As(err, &permanent) {
		err = permanent.Err // let reconfigureVM retry it
	}
	if err != nil {
		return err
	}
	return g.waitTaskCompletion(ctx, &task)
}

// buildReconfigure returns the change that gives vm the group's credentials,
// disk size and the given CPU and memory. It leaves the VM's spec untouched.
func (g *InstanceGroup) buildReconfigure(vm *govcd.VM, size vmSize) (*reconfigureVMParams, error) {
	if err := checkVMSections(vm); err != nil {
		return nil, err
	}
	spec := *vm.VM.VmSpecSection

	if err := g.setCredentials(vm); err != nil {
		return nil, err
	}
	customization := *vm.VM.GuestCustomizationSection
	customization.Xmlns = types.XMLNamespaceVCloud
	customization.Ovf = types.XMLNamespaceOVF

	spec.Modified = boolPointer(true)
	spec.NumCpus = &size.cpus
	if size.coresPerSocket != 0 {
		spec.NumCoresPerSocket = &size.coresPerSocket
	}
	memory := *spec.MemoryResourceMb
	memory.Configured = size.memoryMB
	spec.MemoryResourceMb = &memory

	disks := append([]*types.DiskSettings(nil), spec.DiskSection.DiskSettings...)
	if wanted := int64(g.DiskSizeGB) * 1024; disks[0].SizeMb < wanted {
		first := *disks[0]
		first.SizeMb = wanted
		disks[0] = &first
		spec.DiskSection = &types.DiskSection{DiskSettings: disks}
	} else {
		// vCD treats an unchanged disk section as a change and fails.
		spec.DiskSection = nil
	}

	return &reconfigureVMParams{
		Ovf:                       types.XMLNamespaceOVF,
		Xmlns:                     types.XMLNamespaceVCloud,
		Name:                      vm.VM.Name,
		Description:               vm.VM.Description,
		GuestCustomizationSection: &customization,
		VmSpecSection:             &spec,
	}, nil
}

// wrongSize lists which of CPU, memory and disk vm does not have as requested.
// The disk may be larger than the group's.
func (g *InstanceGroup) wrongSize(vm *govcd.VM, size vmSize) []string {
	if err := checkVMSections(vm); err != nil {
		return []string{err.Error()}
	}
	spec := vm.VM.VmSpecSection
	var wrong []string
	if spec.NumCpus == nil || *spec.NumCpus != size.cpus ||
		(size.coresPerSocket != 0 && (spec.NumCoresPerSocket == nil || *spec.NumCoresPerSocket != size.coresPerSocket)) {
		wrong = append(wrong, "CPU")
	}
	if spec.MemoryResourceMb.Configured != size.memoryMB {
		wrong = append(wrong, "memory")
	}
	if spec.DiskSection.DiskSettings[0].SizeMb < int64(g.DiskSizeGB)*1024 {
		wrong = append(wrong, "disk")
	}
	return wrong
}
