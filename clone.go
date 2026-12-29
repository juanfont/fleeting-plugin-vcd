package vcd

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
)

// The clone request also carries the credentials and disk size, so a VM sized by a
// sizing policy needs no reconfigure (14-20s). Plain CPU and memory numbers do:
// vCD accepts them here but keeps the template's values.

// templateVM is the VM inside a vApp template. The SDK does not read these parts.
type templateVM struct {
	HREF                      string                           `xml:"-"`
	Attrs                     []xml.Attr                       `xml:",any,attr"`
	GuestCustomizationSection *types.GuestCustomizationSection `xml:"GuestCustomizationSection"`
	VmSpecSection             *types.VmSpecSection             `xml:"VmSpecSection"`
	Hardware                  *hardwareSection                 `xml:"VirtualHardwareSection"`
}

// hardwareSection keeps the section's content as text: encoding/xml cannot
// write back the namespaces it reads.
type hardwareSection struct {
	Attrs   []xml.Attr `xml:",any,attr"`
	Content string     `xml:",innerxml"`
}

// cloneParams is a recomposeVApp request. types.ReComposeVAppParams has no room
// for the hardware section.
type cloneParams struct {
	XMLName          xml.Name  `xml:"RecomposeVAppParams"`
	Ovf              string    `xml:"xmlns:ovf,attr"`
	Xsi              string    `xml:"xmlns:xsi,attr"`
	Xmlns            string    `xml:"xmlns,attr"`
	Name             string    `xml:"name,attr"`
	Deploy           bool      `xml:"deploy,attr"`
	PowerOn          bool      `xml:"powerOn,attr"`
	Description      string    `xml:"Description,omitempty"`
	SourcedItem      cloneItem `xml:"SourcedItem"`
	AllEULAsAccepted bool      `xml:"AllEULAsAccepted"`
}

type cloneItem struct {
	Source              *types.Reference     `xml:"Source"`
	InstantiationParams cloneSettings        `xml:"InstantiationParams"`
	StorageProfile      *types.Reference     `xml:"StorageProfile,omitempty"`
	ComputePolicy       *types.ComputePolicy `xml:"ComputePolicy,omitempty"`
}

type cloneSettings struct {
	GuestCustomizationSection *types.GuestCustomizationSection `xml:"GuestCustomizationSection,omitempty"`
	NetworkConnectionSection  *types.NetworkConnectionSection  `xml:"NetworkConnectionSection"`
	Hardware                  *hardwareSection                 `xml:"ovf:VirtualHardwareSection,omitempty"`
}

// readTemplateVM returns the VM inside the template.
func (g *InstanceGroup) readTemplateVM(ctx context.Context, client *govcd.VCDClient, template *govcd.VAppTemplate) (*templateVM, error) {
	children := template.VAppTemplate.Children
	if children == nil || len(children.VM) == 0 {
		return nil, fmt.Errorf("template %q has no VM", template.VAppTemplate.Name)
	}
	return safeVCDCall(ctx, g, "GetTemplateVM", func() (*templateVM, error) {
		vm := &templateVM{HREF: children.VM[0].HREF}
		_, err := client.Client.ExecuteRequest(vm.HREF, http.MethodGet, "", "error reading template VM: %s", nil, vm)
		return vm, err
	})
}

// cloneVM starts cloning the template into vapp.
func (g *InstanceGroup) cloneVM(ctx context.Context, client *govcd.VCDClient, vapp *govcd.VApp, targets *createTargets, name string, network *types.NetworkConnectionSection) (govcd.Task, error) {
	// Holds the password: never log it.
	params, err := g.buildClone(client, vapp, targets, name, network)
	if err != nil {
		return govcd.Task{}, err
	}
	return singleVCDCall(ctx, g, "CloneVM", func() (govcd.Task, error) {
		return client.Client.ExecuteTaskRequest(vapp.VApp.HREF+"/action/recomposeVApp",
			http.MethodPost, types.MimeRecomposeVappParams, "error cloning VM: %s", params)
	}, preserveVApp(vapp))
}

func (g *InstanceGroup) buildClone(client *govcd.VCDClient, vapp *govcd.VApp, targets *createTargets, name string, network *types.NetworkConnectionSection) (*cloneParams, error) {
	customization, err := g.templateCustomization(targets.templateVM)
	if err != nil {
		return nil, err
	}
	params := &cloneParams{
		Ovf: types.XMLNamespaceOVF, Xsi: types.XMLNamespaceXSI, Xmlns: types.XMLNamespaceVCloud,
		Name: vapp.VApp.Name, Description: vapp.VApp.Description, AllEULAsAccepted: true,
		SourcedItem: cloneItem{
			Source: &types.Reference{HREF: targets.templateVM.HREF, Name: name},
			InstantiationParams: cloneSettings{
				GuestCustomizationSection: customization,
				NetworkConnectionSection:  network,
				Hardware:                  g.resizedHardware(targets.templateVM, targets.size),
			},
			StorageProfile: targets.storageProfile,
		},
	}
	if policy := targets.computePolicy; policy != nil && policy.ID != "" {
		href, err := client.Client.OpenApiBuildEndpoint(types.OpenApiPathVersion1_0_0, types.OpenApiEndpointVdcComputePolicies, policy.ID)
		if err != nil {
			return nil, fmt.Errorf("building compute policy URL: %w", err)
		}
		params.SourcedItem.ComputePolicy = &types.ComputePolicy{VmSizingPolicy: &types.Reference{HREF: href.String()}}
	}
	return params, nil
}

// templateCustomization returns the template's guest customization with the
// group's credentials, or nil if the template does not describe its own.
func (g *InstanceGroup) templateCustomization(template *templateVM) (*types.GuestCustomizationSection, error) {
	if template.GuestCustomizationSection == nil || template.VmSpecSection == nil {
		return nil, nil
	}
	section := *template.GuestCustomizationSection
	// These identify the template, not the new VM.
	section.HREF, section.Type, section.VirtualMachineID, section.Link = "", "", "", nil
	section.Info = "Specifies Guest OS Customization Settings"
	vm := &govcd.VM{VM: &types.Vm{GuestCustomizationSection: &section, VmSpecSection: template.VmSpecSection}}
	if err := g.setCredentials(vm); err != nil {
		return nil, err
	}
	return &section, nil
}

// hasCredentials reports whether the clone gave vm the group's credentials.
func (g *InstanceGroup) hasCredentials(vm *govcd.VM, template *templateVM) bool {
	want, err := g.templateCustomization(template)
	got := vm.VM.GuestCustomizationSection
	if err != nil || want == nil || got == nil || got.Enabled == nil || !*got.Enabled {
		return false
	}
	if g.settings.Password != "" && (got.AdminPasswordEnabled == nil || !*got.AdminPasswordEnabled) {
		return false
	}
	script := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r", "")) }
	return got.AdminPassword == want.AdminPassword && script(got.CustomizationScript) == script(want.CustomizationScript)
}

// configureVM changes what the clone did not set, in one task, and fails rather
// than let a VM of the wrong size run jobs.
func (g *InstanceGroup) configureVM(ctx context.Context, client *govcd.VCDClient, vm *govcd.VM, targets *createTargets) error {
	missing := g.wrongSize(vm, targets.size)
	if !g.hasCredentials(vm, targets.templateVM) {
		missing = append(missing, "credentials")
	}
	if len(missing) == 0 {
		g.log.Info("the clone applied all VM settings", "vm", vm.VM.Name, "vm_href", vm.VM.HREF)
		return nil
	}
	g.log.Info("changing VM settings", "missing", strings.Join(missing, ", "),
		"vm", vm.VM.Name, "vm_href", vm.VM.HREF,
		"cpu_count", targets.size.cpus, "cores_per_socket", targets.size.coresPerSocket,
		"memory_mb", targets.size.memoryMB, "disk_size_gb", g.DiskSizeGB)
	start := time.Now()
	if err := g.reconfigureVM(ctx, client, vm, targets.size); err != nil {
		return err
	}
	// vCD has reported success without applying a size.
	if wrong := g.wrongSize(vm, targets.size); len(wrong) != 0 {
		return fmt.Errorf("%w: %s", errSizeNotApplied, strings.Join(wrong, ", "))
	}
	g.log.Info("VM settings applied", "vm", vm.VM.Name, "vm_href", vm.VM.HREF,
		"took", time.Since(start).Round(time.Millisecond))
	return nil
}

var (
	hardwareItem     = regexp.MustCompile(`(?s)<ovf:Item>.*?</ovf:Item>\s*`)
	hardwareItemType = regexp.MustCompile(`<rasd:ResourceType>(\d+)</`)
	hardwareLink     = regexp.MustCompile(`<(?:\w+:)?Link [^>]*/>\s*`)
	diskCapacity     = regexp.MustCompile(`(\bcapacity=")\d+"`)
)

// OVF resource types.
const (
	hardwareCPU     = "3"
	hardwareMemory  = "4"
	hardwareNetwork = "10"
	hardwareDisk    = "17"
)

// resizedHardware returns the template's hardware with the first disk grown to the
// group's disk size and the given CPU and memory, or nil if the disk need not grow.
func (g *InstanceGroup) resizedHardware(template *templateVM, size vmSize) *hardwareSection {
	if template.Hardware == nil || template.VmSpecSection == nil || template.VmSpecSection.DiskSection == nil {
		return nil
	}
	disks := template.VmSpecSection.DiskSection.DiskSettings
	if len(disks) == 0 || disks[0].SizeMb >= int64(g.DiskSizeGB)*1024 {
		return nil
	}
	growDisk := true
	content := hardwareLink.ReplaceAllString(template.Hardware.Content, "")
	content = hardwareItem.ReplaceAllStringFunc(content, func(item string) string {
		kind := hardwareItemType.FindStringSubmatch(item)
		if kind == nil {
			return item
		}
		switch kind[1] {
		case hardwareNetwork:
			return "" // set by the network section
		case hardwareCPU:
			item = setElement(item, "rasd:VirtualQuantity", fmt.Sprint(size.cpus))
			item = setElement(item, "rasd:ElementName", fmt.Sprintf("%d virtual CPU(s)", size.cpus))
			if size.coresPerSocket != 0 {
				item = setElement(item, "vmw:CoresPerSocket", fmt.Sprint(size.coresPerSocket))
			}
		case hardwareMemory:
			item = setElement(item, "rasd:VirtualQuantity", fmt.Sprint(size.memoryMB))
			return setElement(item, "rasd:ElementName", fmt.Sprintf("%d MB of memory", size.memoryMB))
		case hardwareDisk:
			if growDisk {
				growDisk = false
				item = diskCapacity.ReplaceAllString(item, fmt.Sprintf(`${1}%d"`, g.DiskSizeGB*1024))
				return setElement(item, "rasd:VirtualQuantity", fmt.Sprint(int64(g.DiskSizeGB)<<30))
			}
		}
		return item
	})

	section := &hardwareSection{Content: content}
	seen := map[string]bool{"ovf": true, "xsi": true} // declared on the request
	for _, attrs := range [][]xml.Attr{template.Hardware.Attrs, template.Attrs} {
		for _, a := range attrs {
			if a.Name.Space == "xmlns" && !seen[a.Name.Local] {
				seen[a.Name.Local] = true
				section.Attrs = append(section.Attrs, xml.Attr{Name: xml.Name{Local: "xmlns:" + a.Name.Local}, Value: a.Value})
			}
		}
	}
	return section
}

// setElement replaces the text of a non-empty element.
func setElement(item, element, value string) string {
	return regexp.MustCompile(`(<`+element+`(?: [^>]*)?>)[^<]*(</`+element+`>)`).ReplaceAllString(item, "${1}"+value+"${2}")
}
