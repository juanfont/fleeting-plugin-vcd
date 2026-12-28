package vcd

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"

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
func (g *InstanceGroup) reconfigureVM(ctx context.Context, client *govcd.VCDClient, vm *govcd.VM) error {
	// Holds the password: never log it.
	params, err := g.buildReconfigure(vm)
	if err != nil {
		return fmt.Errorf("reconfiguring VM: %w", err)
	}

	task, err := safeVCDCall(ctx, g, "ReconfigureVM", func() (govcd.Task, error) {
		return client.Client.ExecuteTaskRequestWithApiVersion(vm.VM.HREF+"/action/reconfigureVm",
			http.MethodPost, types.MimeVM, "error reconfiguring VM: %s", params,
			// The spec's Firmware field needs API 37.1.
			client.Client.GetSpecificApiVersionOnCondition(">=37.1", "37.1"))
	})
	if err == nil {
		err = g.waitTaskCompletion(ctx, &task)
	}
	if err != nil {
		return fmt.Errorf("reconfiguring VM: %w", err)
	}

	return safeVCDCallVoid(ctx, g, "Refresh VM(reconfigure)", vm.Refresh, preserveVM(vm))
}

// buildReconfigure returns the change that gives vm the group's credentials and
// size. It leaves the VM's spec untouched.
func (g *InstanceGroup) buildReconfigure(vm *govcd.VM) (*reconfigureVMParams, error) {
	if vm.VM.GuestCustomizationSection == nil {
		return nil, errors.New("guest customization section not found")
	}
	if vm.VM.VmSpecSection == nil {
		return nil, errors.New("VM spec section not found")
	}
	spec := *vm.VM.VmSpecSection
	if spec.MemoryResourceMb == nil {
		return nil, errors.New("memory section not found")
	}
	if spec.DiskSection == nil || len(spec.DiskSection.DiskSettings) == 0 {
		return nil, errDiskSectionNotFound
	}

	if err := g.setCredentials(vm); err != nil {
		return nil, err
	}
	customization := *vm.VM.GuestCustomizationSection
	customization.Xmlns = types.XMLNamespaceVCloud
	customization.Ovf = types.XMLNamespaceOVF

	spec.Modified = boolPointer(true)
	spec.NumCpus = &g.CPUCount
	spec.NumCoresPerSocket = &g.CoresPerSocket
	memory := *spec.MemoryResourceMb
	memory.Configured = g.MemoryMB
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
