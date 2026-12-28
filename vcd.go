package vcd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
	"golang.org/x/crypto/ssh"
)

var (
	errTemplateNotReady           = errors.New("template not ready (status != 8)")
	errUnexpectedNumberOfVMs      = errors.New("unexpected number of VMs in template")
	errDiskSectionNotFound        = errors.New("disk section not found")
	errCouldNotExecuteTaskRequest = errors.New("could not execute task request")
)

// isEntityNotFoundError returns true if the error indicates the VCD entity no longer exists.
// vCD reports this as a 403 "... entity <id> does not exist." and the SDK as ErrorEntityNotFound.
func isEntityNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, govcd.ErrorEntityNotFound) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "could not be found") ||
		strings.Contains(msg, "[ENF]")
}

const (
	deleteInstanceTimeout        = 60 * time.Minute
	refreshBackoffMaxInterval    = 1 * time.Minute
	refreshBackoffMaxElapsedTime = 20 * time.Minute

	sshReadinessTimeout       = 5 * time.Minute
	sshReadinessRetryInterval = 5 * time.Second
	sshHandshakeTimeout       = 10 * time.Second

	// pollReadTimeout bounds each vCD read made by the reconciler's poll so a
	// slow or vanished entity cannot hold up dispatch.
	pollReadTimeout = 30 * time.Second

	vcdAPIVersion = "38.1"
)

type trustedPlatformModuleEdit struct {
	XMLName    xml.Name `xml:"root:TrustedPlatformModule"`
	Xmlns      string   `xml:"xmlns:root,attr"`
	TpmPresent bool     `xml:"root:TpmPresent"`
}

// waitForSSHReadiness attempts a full SSH handshake to verify the VM is reachable
// and sshd is functioning. It uses the same credentials that the runner/taskscaler
// will use (from ConnectorConfig), so if this succeeds, the runner will be able to
// connect too.
func (g *InstanceGroup) waitForSSHReadiness(ctx context.Context, ipAddress string) error {
	addr := net.JoinHostPort(ipAddress, strconv.Itoa(g.sshPort()))
	config, err := g.sshClientConfig()
	if err != nil {
		return err
	}
	if config == nil {
		// No static credentials configured — skip the SSH check.
		// The runner will handle authentication itself.
		g.log.Warn("skipping SSH readiness check: no static credentials configured")
		return nil
	}
	username := config.User

	g.log.Info("waiting for SSH readiness", "addr", addr, "username", username)

	ctx, cancel := context.WithTimeout(ctx, sshReadinessTimeout)
	defer cancel()
	dialer := net.Dialer{Timeout: sshHandshakeTimeout}
	var lastErr error
	for {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			// ssh.NewClientConn takes no context; bound the handshake itself.
			_ = conn.SetDeadline(time.Now().Add(sshHandshakeTimeout))
			sshConn, chans, reqs, hsErr := ssh.NewClientConn(conn, addr, config)
			if hsErr == nil {
				ssh.NewClient(sshConn, chans, reqs).Close()
				g.log.Info("SSH readiness check passed", "addr", addr)
				return nil
			}
			conn.Close()
			err = hsErr
			g.log.Debug("SSH handshake failed", "addr", addr, "error", err)
		} else {
			g.log.Debug("SSH not reachable yet", "addr", addr, "error", err)
		}
		lastErr = err
		if waitErr := sleepContext(ctx, sshReadinessRetryInterval); waitErr != nil {
			return fmt.Errorf("SSH readiness check for %s: %w (last error: %v)", addr, waitErr, lastErr)
		}
	}
}

func (g *InstanceGroup) sshPort() int {
	if g.settings.ProtocolPort != 0 {
		return g.settings.ProtocolPort
	}
	return 22
}

func (g *InstanceGroup) isWindows() bool {
	return strings.Contains(strings.ToLower(g.settings.OS), "windows")
}

// sshClientConfig builds the SSH config from the connector credentials the
// runner uses. It returns nil, nil when no static credentials are configured.
func (g *InstanceGroup) sshClientConfig() (*ssh.ClientConfig, error) {
	var authMethods []ssh.AuthMethod
	if g.settings.Password != "" {
		authMethods = append(authMethods, ssh.Password(g.settings.Password))
	}
	if g.settings.Key != nil {
		signer, err := ssh.ParsePrivateKey(g.settings.Key)
		if err != nil {
			return nil, fmt.Errorf("failed to parse SSH key: %w", err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}
	if len(authMethods) == 0 {
		return nil, nil
	}
	// Same user as ConnectInfo.
	username := "root"
	if g.isWindows() {
		username = "Administrator"
	}
	return &ssh.ClientConfig{
		User:            username,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         sshHandshakeTimeout,
	}, nil
}

// createResult holds the result of a successful instance creation.
type createResult struct {
	VAppHREF  string
	VAppName  string
	VMName    string
	IPAddress string
	OSType    string
}

func (g *InstanceGroup) createInstance(ctx context.Context) (result *createResult, err error) {
	var vAppName string
	var completed bool

	// Panic recovery + cleanup on failure
	defer func() {
		if r := recover(); r != nil {
			g.log.Error("Panic recovered in createInstance", "panic", r, "vapp_name", vAppName)
			err = fmt.Errorf("panic in createInstance: %v", r)
		}

		if !completed && vAppName != "" {
			g.log.Warn("createInstance did not complete successfully, cleaning up",
				"vapp_name", vAppName,
				"error", err,
			)
			g.failedCreateCleanups.LoadOrStore(vAppName, time.Now())
			// Ownership passes to the failed-create cleanup.
			g.inflightCreates.Delete(vAppName)
		}
	}()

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

	tmpl, err := g.getVAppTemplate(ctx)
	if err != nil {
		g.log.Error("error getting vApp template", "error", err)
		return nil, err
	}

	g.log.Info("vApp template found", "vapp_template", tmpl.VAppTemplate.Name)

	network, err := safeVCDCall(ctx, g, "GetOrgVdcNetworkByName", func() (*govcd.OrgVDCNetwork, error) {
		return vdc.GetOrgVdcNetworkByName(g.Network, true)
	})
	if err != nil {
		return nil, err
	}

	storageProfile, err := g.getStorageProfile(ctx)
	if err != nil {
		g.log.Error("error getting storage profile", "error", err)
		return nil, err
	}

	vAppName, err = generateVMName(g.VAppNamePrefix)
	if err != nil {
		return nil, err
	}
	// Discovery must not treat this vApp as a leftover until the reconciler
	// has stored its HREF (see createRecorded).
	g.inflightCreates.Store(vAppName, struct{}{})

	g.log.Info("Creating a new vApp", "vapp", vAppName, "template", tmpl.VAppTemplate.Name)
	networks := []*types.OrgVDCNetwork{}
	networks = append(networks, network.OrgVDCNetwork)

	description := fmt.Sprintf("VM created by the %s GitLab Fleeting runner", g.Name)

	// Step 1: Create empty vApp (fast — returns immediately with HREF)
	vapp, err := g.createRawVApp(ctx, client, vdc, vAppName, description)
	if err != nil {
		g.log.Error("error creating empty vApp", "error", err)
		return nil, err
	}

	g.log.Info("empty vApp created", "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name)

	// Step 2: Add metadata tag IMMEDIATELY (fast — makes vApp visible to reconciler)
	if err = safeVCDCallVoid(ctx, g, "AddMetadataEntryWithVisibility", func() error {
		return vapp.AddMetadataEntryWithVisibility(
			instanceGroupMetadataKey,
			g.InstanceGroupName,
			types.MetadataStringValue,
			types.MetadataReadWriteVisibility,
			false, // isSystem
		)
	}, preserveVApp(vapp)); err != nil {
		g.log.Error("error adding metadata to vApp",
			"error", err,
			"vapp_href", vapp.VApp.HREF,
			"vapp", vapp.VApp.Name,
		)
		return nil, err
	}

	// Step 3: Add org network to vApp (fast — required before adding VM with network)
	networkTask, err := singleVCDCall(ctx, g, "AddRAWNetworkConfig", func() (govcd.Task, error) {
		g.log.Info("adding network config to vApp", "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name, "networks", networks)
		return vapp.AddRAWNetworkConfig(networks)
	}, preserveVApp(vapp))
	if err == nil {
		err = g.waitTaskCompletion(ctx, &networkTask)
	}
	if err != nil {
		g.log.Error("error adding network config to vApp",
			"error", err,
			"vapp_href", vapp.VApp.HREF,
			"vapp", vapp.VApp.Name,
		)
		return nil, err
	}

	// Step 4: Add VM from template (SLOW — this is the expensive operation)
	netSection, err := g.getVMNetworkConnectionSection()
	if err != nil {
		return nil, err
	}

	// TODO(juan): If we have configured a compute policy, we should use it instead of the default one.
	computePolicy, err := g.getDefaultComputePolicy(ctx)
	if err != nil {
		g.log.Warn("error getting default compute policy, using default one", "error", err)
		computePolicy = nil
	} else {
		g.log.Info("using compute policy", "compute_policy", computePolicy.Name)
	}

	addVMTask, err := singleVCDCall(ctx, g, "AddNewVMWithStorageProfile", func() (govcd.Task, error) {
		g.log.Info("adding VM to vApp", "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name, "netSection", netSection, "storageProfile", storageProfile)
		return vapp.AddNewVMWithComputePolicy(
			vAppName,
			*tmpl,
			netSection,
			storageProfile,
			computePolicy,
			true,
		)
	}, preserveVApp(vapp))
	if err != nil {
		g.log.Error("error adding VM to vApp", "error", err,
			"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name)
		return nil, err
	}

	if err = g.waitTaskCompletion(ctx, &addVMTask); err != nil {
		g.log.Error("error waiting for AddNewVMWithStorageProfile", "error", err)
		return nil, err
	}

	// Step 5: Refresh vApp to get Children.VM[0]
	if err = safeVCDCallVoid(ctx, g, "Refresh vApp after AddVM", func() error {
		return vapp.Refresh()
	}, preserveVApp(vapp)); err != nil {
		g.log.Error("error refreshing vApp after adding VM", "error", err,
			"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name)
		return nil, err
	}

	if vapp.VApp.Children == nil || len(vapp.VApp.Children.VM) != 1 {
		vmCount := 0
		if vapp.VApp.Children != nil {
			vmCount = len(vapp.VApp.Children.VM)
		}
		g.log.Error("vapp has unexpected number of VMs after AddNewVMWithStorageProfile",
			"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
			"expected", 1, "got", vmCount)
		return nil, errUnexpectedNumberOfVMs
	}

	g.log.Info("waiting for VM to be fully created",
		"vapp_href", vapp.VApp.HREF,
		"vapp", vapp.VApp.Name,
		"vm_href", vapp.VApp.Children.VM[0].HREF,
		"vm", vapp.VApp.Children.VM[0].Name,
	)

	vm, err := g.waitForVMCreation(ctx, client, vapp)
	if err != nil {
		return nil, err
	}

	g.log.Info("VM is created",
		"vm", vm.VM.Name, "vm_href", vm.VM.HREF,
		"vapp_href", vapp.VApp.HREF,
		"vapp", vapp.VApp.Name,
	)

	g.log.Info("injecting credentials", "vm", vm.VM.Name)

	err = g.injectCredentials(ctx, vm)
	if err != nil {
		return nil, err
	}

	if vmRequiresTPM(vm) {
		tpmTask, err := g.changeVMTpm(ctx, client, vm, true)
		if err != nil {
			return nil, err
		}
		if err = g.waitTaskCompletion(ctx, tpmTask); err != nil {
			return nil, err
		}
	}

	if g.NestedVirtualization && !vm.VM.NestedHypervisorEnabled {
		g.log.Info("enabling nested virtualization", "vm", vm.VM.Name,
			"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name)
		if err = g.enableNestedVirtualization(ctx, vm); err != nil {
			return nil, err
		}
	}

	g.log.Debug("refreshing VM", "vm", vm.VM.Name)

	if err = safeVCDCallVoid(ctx, g, "Refresh VM", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	g.log.Info(
		"changing CPU and core count", "vm", vm.VM.Name,
		"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
		"cpu_count", g.CPUCount, "cores_per_socket", g.CoresPerSocket,
	)

	if err = safeVCDCallVoid(ctx, g, "ChangeCPUAndCoreCount", func() error {
		return vm.ChangeCPUAndCoreCount(&g.CPUCount, &g.CoresPerSocket)
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	g.log.Info(
		"changing memory", "vm", vm.VM.Name, "vapp_href",
		vapp.VApp.HREF, "vapp", vapp.VApp.Name,
		"memory_mb", g.MemoryMB,
	)

	if err = safeVCDCallVoid(ctx, g, "ChangeMemory", func() error {
		return vm.ChangeMemory(g.MemoryMB)
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	g.log.Info(
		"changing disk size", "vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
		"disk_size_gb", g.DiskSizeGB,
	)

	vm, err = g.changeDiskSize(ctx, vm)
	if err != nil {
		return nil, err
	}

	g.log.Info("disk size changed, refreshing VM",
		"vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
	)

	if err = safeVCDCallVoid(ctx, g, "Refresh VM after disk", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	g.log.Info("getting primary IP address",
		"vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
	)

	ipAddress, err := getPrimaryIPAddress(vm)
	if err != nil {
		g.log.Error("error getting primary IP address while creating instance",
			"vapp_href", vapp.VApp.HREF,
			"vapp_name", vapp.VApp.Name,
			"vm_name", vm.VM.Name,
			"error", err)
		return nil, err
	}

	g.log.Info("powering on VM",
		"vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
		"ip_address", ipAddress,
	)

	powerTask, err := safeVCDCall(ctx, g, "PowerOn", func() (*govcd.Task, error) {
		t, err := vm.PowerOn()
		if err != nil {
			return nil, err
		}
		return &t, nil
	}, preserveVM(vm))
	if err != nil {
		g.log.Error("error powering on VM", "error", err,
			"vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
		)
		return nil, err
	}

	if err = g.waitTaskCompletion(ctx, powerTask); err != nil {
		return nil, err
	}

	g.log.Debug("VM reported as powered on", "vm", vm.VM.Name)

	vmStatus, err := safeVCDCall(ctx, g, "GetStatus", func() (string, error) {
		return vm.GetStatus()
	}, preserveVM(vm))
	if err != nil || vmStatus != "POWERED_ON" {
		return nil, fmt.Errorf("vm %s is not powered on: status=%s err=%v", vm.VM.Name, vmStatus, err)
	}

	// Windows customization may reboot the VM after SSH first answers.
	if err := g.waitForWindowsStability(ctx, ipAddress); err != nil {
		return nil, err
	}

	// Verify the VM is actually reachable via SSH before declaring success.
	// This catches VMs that boot but have broken networking, sshd not starting, etc.
	if err := g.waitForSSHReadiness(ctx, ipAddress); err != nil {
		g.log.Error("SSH readiness check failed", "error", err,
			"vm", vm.VM.Name, "vapp_href", vapp.VApp.HREF, "ip_address", ipAddress,
		)
		return nil, fmt.Errorf("VM powered on but not reachable via SSH: %w", err)
	}

	// Last step before taskscaler may hand the VM a job.
	if err := g.runHook(ctx, hookBeforeReady, g.BeforeReadyScript, g.beforeReadyTimeout,
		hookTarget{vAppName: vapp.VApp.Name, vmName: vm.VM.Name, ip: ipAddress}); err != nil {
		return nil, err
	}

	g.log.Info("instance created successfully",
		"vapp_name", vapp.VApp.Name,
		"vapp_href", vapp.VApp.HREF,
		"vm_name", vm.VM.Name,
	)

	var osType string
	if vm.VM.VmSpecSection != nil {
		osType = vm.VM.VmSpecSection.OsType
	}

	// Mark creation as complete - this prevents the cleanup defer from running
	completed = true
	return &createResult{
		VAppHREF:  vapp.VApp.HREF,
		VAppName:  vapp.VApp.Name,
		VMName:    vm.VM.Name,
		IPAddress: ipAddress,
		OSType:    osType,
	}, nil
}

// getInstancesInInstanceGroup lists the group's vApps. Every vCD read is bounded
// by pollReadTimeout. It returns an error when the group cannot be listed, so a
// failed poll is never mistaken for an empty group.
func (g *InstanceGroup) getInstancesInInstanceGroup(ctx context.Context) (vApps []*govcd.VApp, unread []string, err error) {
	// Recover from panics in VCD library (known issue with SearchByFilter).
	defer func() {
		if r := recover(); r != nil {
			vApps, unread, err = nil, nil, fmt.Errorf("panic listing instance group vApps: %v", r)
		}
	}()
	read := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, pollReadTimeout) }

	client, err := g.getVCDClient()
	if err != nil {
		return nil, nil, err
	}

	readCtx, cancel := read()
	org, err := safeVCDCall(readCtx, g, "GetOrgByName(poll)", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	cancel()
	if err != nil {
		return nil, nil, err
	}

	readCtx, cancel = read()
	vdc, err := safeVCDCall(readCtx, g, "GetVDCByName(poll)", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, true)
	})
	cancel()
	if err != nil {
		return nil, nil, err
	}

	criteria := &govcd.FilterDef{
		Filters: map[string]string{
			"name_regex": fmt.Sprintf("^%s", g.VAppNamePrefix),
		},
		Metadata: []govcd.MetadataDef{
			{
				Key:      instanceGroupMetadataKey,
				Type:     "STRING",
				Value:    g.InstanceGroupName,
				IsSystem: false,
			},
		},
		UseMetadataApiFilter: true,
	}

	type searchResult struct {
		results     []govcd.QueryItem
		explanation string
	}
	readCtx, cancel = read()
	sr, err := safeVCDCall(readCtx, g, "SearchByFilter", func() (searchResult, error) {
		results, explanation, err := client.Client.SearchByFilter(types.QtVapp, criteria)
		return searchResult{results, explanation}, err
	})
	cancel()
	if err != nil {
		return nil, nil, err
	}

	listed := make([]listedVApp, 0, len(sr.results))
	for _, result := range sr.results {
		listed = append(listed, listedVApp{href: result.GetHref(), name: result.GetName()})
	}
	vApps, unread = g.readListedVApps(listed, func(href string) (*govcd.VApp, error) {
		readCtx, cancel := read()
		defer cancel()
		return safeVCDCall(readCtx, g, "GetVAppByHref(poll)", notFoundIsPermanent(func() (*govcd.VApp, error) {
			return vdc.GetVAppByHref(href)
		}))
	})
	return vApps, unread, nil
}

// listedVApp is a vApp returned by the group search, before it is read.
type listedVApp struct{ href, name string }

// readListedVApps reads each listed vApp. A vApp that no longer exists is
// dropped. The first other failure (typically the read deadline) stops the
// reads: that vApp and every one after it are returned as unread, so a slow
// vCD costs one read deadline per poll, not one per vApp, and callers can tell
// a vApp we failed to read from one that is gone.
func (g *InstanceGroup) readListedVApps(listed []listedVApp, read func(href string) (*govcd.VApp, error)) (vApps []*govcd.VApp, unread []string) {
	for i, item := range listed {
		vApp, err := read(item.href)
		if err == nil {
			vApps = append(vApps, vApp)
			continue
		}
		if isEntityNotFoundError(err) {
			g.log.Debug("listed vApp no longer exists", "name", item.name, "href", item.href)
			continue
		}
		g.log.Warn("error getting vApp; leaving the remaining reads to the next poll",
			"name", item.name, "href", item.href, "remaining", len(listed)-i, "error", err)
		for _, rest := range listed[i:] {
			unread = append(unread, rest.href)
		}
		break
	}
	return vApps, unread
}

// pollVM reads the IP address and OS type of a VM for the reconciler's poll.
func (g *InstanceGroup) pollVM(ctx context.Context, vmHREF string) (*vmPollResult, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}
	return safeVCDCall(ctx, g, "refresh VM for poll", func() (*vmPollResult, error) {
		vm := govcd.NewVM(&client.Client)
		vm.VM.HREF = vmHREF
		if err := vm.Refresh(); err != nil {
			if isEntityNotFoundError(err) {
				return nil, backoff.Permanent(err)
			}
			return nil, err
		}
		ip, _ := getPrimaryIPAddress(vm)
		var osType string
		if vm.VM.VmSpecSection != nil {
			osType = vm.VM.VmSpecSection.OsType
		}
		return &vmPollResult{IP: ip, OSType: osType}, nil
	})
}

// ownsVApp reports whether a vApp belongs to a create that is still in flight
// or awaiting failed-create cleanup, so discovery must not treat it as a leftover.
func (g *InstanceGroup) ownsVApp(name string) bool {
	if _, ok := g.inflightCreates.Load(name); ok {
		return true
	}
	_, ok := g.failedCreateCleanups.Load(name)
	return ok
}

// createRecorded releases ownership once the reconciler has stored the HREF.
func (g *InstanceGroup) createRecorded(name string) {
	g.inflightCreates.Delete(name)
}

func (g *InstanceGroup) cleanUpInstanceByName(name string) error {
	client, err := g.getVCDClient()
	if err != nil {
		return err
	}

	org, err := safeVCDCall(context.Background(), g, "GetOrgByName(cleanup)", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return err
	}

	vdc, err := safeVCDCall(context.Background(), g, "GetVDCByName(cleanup)", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, true)
	})
	if err != nil {
		return err
	}

	vapp, err := safeVCDCall(context.Background(), g, "GetVAppByName(cleanup)", func() (*govcd.VApp, error) {
		vapp, err := vdc.GetVAppByName(name, true)
		if errors.Is(err, govcd.ErrorEntityNotFound) {
			return nil, backoff.Permanent(err)
		}
		return vapp, err
	})
	if err != nil {
		return err
	}

	return g.deleteInstance(vapp.VApp.HREF)
}

func (g *InstanceGroup) deleteInstance(href string) (err error) {
	g.log.Info("deleting instance", "href", href)

	client, err := g.getVCDClient()
	if err != nil {
		return err
	}

	var vapp *govcd.VApp
	refreshVappOp := func() error {
		vapp = govcd.NewVApp(&client.Client)
		vapp.VApp.HREF = href
		err := safeVCDCallVoid(context.Background(), g, "Refresh vApp(delete)", func() error {
			return vapp.Refresh()
		}, preserveVApp(vapp))
		if err != nil {
			if isEntityNotFoundError(err) {
				g.log.Info("vApp no longer exists, treating as already deleted", "href", href)
				return nil
			}
			g.log.Warn("failed to refresh vApp, retrying...",
				"href", href,
				"error", err)
			return err
		}
		return nil
	}

	err = backoff.Retry(
		refreshVappOp,
		backoff.NewExponentialBackOff(
			backoff.WithMaxElapsedTime(refreshBackoffMaxElapsedTime),
			backoff.WithMaxInterval(refreshBackoffMaxInterval),
		),
	)
	if err != nil {
		g.log.Error("error refreshing vapp", "href", href, "error", err)
		return err
	}

	// If the vApp was not found (entity doesn't exist), it's already deleted
	if vapp.VApp.Name == "" {
		return nil
	}

	g.log.Debug("deleting vapp", "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name)

	// If no VMs in vApp (empty vApp from interrupted creation), skip VM handling
	if vapp.VApp.Children == nil || len(vapp.VApp.Children.VM) == 0 {
		g.log.Info("deleting empty vApp (no VMs)", "href", href, "vapp", vapp.VApp.Name)
		emptyDelTask, delErr := safeVCDCall(context.Background(), g, "Delete(emptyVApp)", func() (govcd.Task, error) {
			return vapp.Delete()
		}, preserveVApp(vapp))
		if delErr != nil {
			g.log.Error("error deleting empty vApp", "href", href, "error", delErr)
			return delErr
		}
		return g.waitTaskCompletion(context.Background(), &emptyDelTask)
	}

	if len(vapp.VApp.Children.VM) != 1 {
		g.log.Error("vapp has unexpected number of VMs on delete", "href", href, "vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name, "expected 1 VM, got", len(vapp.VApp.Children.VM))
		return errUnexpectedNumberOfVMs
	}

	vm := govcd.NewVM(&client.Client)
	vm.VM.HREF = vapp.VApp.Children.VM[0].HREF
	err = safeVCDCallVoid(context.Background(), g, "Refresh VM for delete", func() error {
		return vm.Refresh()
	}, preserveVM(vm))
	if err != nil {
		if isEntityNotFoundError(err) {
			g.log.Info("VM no longer exists, skipping VM-level cleanup", "href", href, "vm_href", vm.VM.HREF)
		} else {
			g.log.Error("error refreshing vm for deletion, skipping VM-level cleanup",
				"vapp_href", vapp.VApp.HREF, "vapp", vapp.VApp.Name,
				"href", href, "vm_href", vm.VM.HREF, "error", err)
		}
		// Fall through to delete the vApp directly — skip PowerOff/Undeploy since we can't refresh the VM
		fallbackTask, delErr := safeVCDCall(context.Background(), g, "Delete(fallback)", func() (govcd.Task, error) {
			return vapp.Delete()
		}, preserveVApp(vapp))
		if delErr != nil {
			return delErr
		}
		return g.waitTaskCompletion(context.Background(), &fallbackTask)
	}

	ctx, cancel := context.WithTimeout(context.Background(), deleteInstanceTimeout)
	defer cancel()

	err = g.waitForTasksCompletion(ctx, vapp, vm)
	if err != nil {
		return err
	}

	g.log.Debug("powering off vapp",
		"vapp_href", vapp.VApp.HREF,
		"vapp", vapp.VApp.Name,
		"statusStr", types.VAppStatuses[vapp.VApp.Status],
		"statusInt", vapp.VApp.Status,
	)

	powerOffTask, err := safeVCDCall(context.Background(), g, "PowerOff", func() (govcd.Task, error) {
		return vapp.PowerOff()
	}, preserveVApp(vapp))
	if err != nil {
		g.log.Info("unable to power off as it's already powered off", "error", err, "vapp", vapp.VApp.Name)
	} else {
		if err = g.waitTaskCompletion(context.Background(), &powerOffTask); err != nil {
			return err
		}
	}

	undeployTask, err := safeVCDCall(context.Background(), g, "Undeploy", func() (govcd.Task, error) {
		return vapp.Undeploy()
	}, preserveVApp(vapp))
	if err != nil {
		g.log.Info("unable to undeploy VApp, probably because it is already off", "error", err, "vapp", vapp.VApp.Name)
	} else {
		if err = g.waitTaskCompletion(context.Background(), &undeployTask); err != nil {
			return err
		}
	}

	deleteTask, err := safeVCDCall(context.Background(), g, "Delete", func() (govcd.Task, error) {
		return vapp.Delete()
	}, preserveVApp(vapp))
	if err != nil {
		g.log.Error("error deleting vapp, will be retried by reconciler", "href", href, "error", err)
		return err
	}

	if err = g.waitTaskCompletion(context.Background(), &deleteTask); err != nil {
		return err
	}

	return nil
}

func (g *InstanceGroup) getStorageProfile(ctx context.Context) (*types.Reference, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}

	org, err := safeVCDCall(ctx, g, "GetOrgByName(storage)", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return nil, err
	}

	vdc, err := safeVCDCall(ctx, g, "GetVDCByName(storage)", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, false)
	})
	if err != nil {
		return nil, err
	}

	storageProfile, err := safeVCDCall(ctx, g, "FindStorageProfileReference", func() (types.Reference, error) {
		return vdc.FindStorageProfileReference(g.StorageProfile)
	})
	if err != nil {
		return nil, err
	}

	return &storageProfile, nil
}

func (g *InstanceGroup) renameVM(client *govcd.VCDClient, vm *govcd.VM, name string) (*govcd.VM, error) {
	vm.VM.GuestCustomizationSection.ComputerName = name
	if err := safeVCDCallVoid(context.Background(), g, "SetGuestCustomizationSection(rename)", func() error {
		_, err := vm.SetGuestCustomizationSection(vm.VM.GuestCustomizationSection)
		return err
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	apiEndpoint, _ := url.ParseRequestURI(vm.VM.HREF + "/action/reconfigureVm")
	renameTask, err := safeVCDCall(context.Background(), g, "ExecuteTaskRequest(rename)", func() (govcd.Task, error) {
		return client.Client.ExecuteTaskRequest(apiEndpoint.String(), http.MethodPost,
			types.MimeVM, "error modifying VM: %s", &types.Vm{
				Xmlns: types.XMLNamespaceVCloud,
				Ovf:   types.XMLNamespaceOVF,
				Name:  name,
			})
	})
	if err != nil {
		return nil, err
	}
	if err = g.waitTaskCompletion(context.Background(), &renameTask); err != nil {
		return nil, err
	}

	if err = safeVCDCallVoid(context.Background(), g, "Refresh VM(rename)", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	return vm, nil
}

func (g *InstanceGroup) changeDiskSize(ctx context.Context, vm *govcd.VM) (*govcd.VM, error) {
	if vm.VM.VmSpecSection.DiskSection == nil || len(vm.VM.VmSpecSection.DiskSection.DiskSettings) == 0 {
		g.log.Error("disk section not found")
		return nil, errDiskSectionNotFound
	}

	if vm.VM.VmSpecSection.DiskSection.DiskSettings[0].SizeMb >= int64(g.DiskSizeGB)*1024 {
		g.log.Info("current disk size is >= of the desired size. doing nothing.", "size", vm.VM.VmSpecSection.DiskSection.DiskSettings[0].SizeMb)
		return vm, nil
	}

	g.log.Debug("changing disk size to", "size", g.DiskSizeGB)
	vm.VM.VmSpecSection.DiskSection.DiskSettings[0].SizeMb = int64(g.DiskSizeGB) * 1024
	vm, err := safeVCDCall(ctx, g, "UpdateVmSpecSection(disk)", func() (*govcd.VM, error) {
		return vm.UpdateVmSpecSection(vm.VM.VmSpecSection, "")
	}, preserveVM(vm))
	if err != nil {
		return nil, err
	}

	if err = safeVCDCallVoid(ctx, g, "Refresh VM(disk)", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	return vm, nil
}

func (g *InstanceGroup) getVMFromVAppHREF(vAppHREF string) (*govcd.VM, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}

	vapp := govcd.NewVApp(&client.Client)
	vapp.VApp.HREF = vAppHREF
	if err = safeVCDCallVoid(context.Background(), g, "Refresh vApp(getVM)", func() error {
		return vapp.Refresh()
	}, preserveVApp(vapp)); err != nil {
		return nil, err
	}

	if vapp.VApp.Children == nil || len(vapp.VApp.Children.VM) == 0 {
		return nil, fmt.Errorf("vApp %s has no VMs (creation may still be in progress)", vAppHREF)
	}
	if len(vapp.VApp.Children.VM) != 1 {
		return nil, errUnexpectedNumberOfVMs
	}

	vm := govcd.NewVM(&client.Client)
	vm.VM.HREF = vapp.VApp.Children.VM[0].HREF
	if err = safeVCDCallVoid(context.Background(), g, "Refresh VM(getVM)", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	return vm, nil
}

func (g *InstanceGroup) getVAppTemplate(ctx context.Context) (*govcd.VAppTemplate, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}

	org, err := safeVCDCall(ctx, g, "GetOrgByName(template)", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return nil, err
	}

	catalog, err := safeVCDCall(ctx, g, "GetCatalogByName", func() (*govcd.Catalog, error) {
		return org.GetCatalogByName(g.Catalog, true)
	})
	if err != nil {
		return nil, err
	}

	catalogItem, err := safeVCDCall(ctx, g, "GetCatalogItemByName", func() (*govcd.CatalogItem, error) {
		return catalog.GetCatalogItemByName(g.Template, true)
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

func (g *InstanceGroup) getVMNetworkConnectionSection() (*types.NetworkConnectionSection, error) {
	netConn := &types.NetworkConnection{}
	netSection := &types.NetworkConnectionSection{}
	netSection.NetworkConnection = append(netSection.NetworkConnection, netConn)
	netConn = netSection.NetworkConnection[0]

	switch g.IPAllocationMode {
	case "DHCP":
		netConn.IPAddressAllocationMode = types.IPAllocationModeDHCP
	case "POOL":
		netConn.IPAddressAllocationMode = types.IPAllocationModePool
	default:
		return nil, fmt.Errorf("invalid IP allocation mode: %s", g.IPAllocationMode)
	}

	netConn.NetworkConnectionIndex = 0
	netConn.IsConnected = true
	netConn.NeedsCustomization = true
	netConn.Network = g.Network

	return netSection, nil
}

func (g *InstanceGroup) getDefaultComputePolicy(ctx context.Context) (*types.VdcComputePolicy, error) {
	client, err := g.getVCDClient()
	if err != nil {
		return nil, err
	}

	org, err := safeVCDCall(ctx, g, "GetOrgByName(computePolicy)", func() (*govcd.Org, error) {
		return client.GetOrgByName(g.Org)
	})
	if err != nil {
		return nil, err
	}

	vdc, err := safeVCDCall(ctx, g, "GetVDCByName(computePolicy)", func() (*govcd.Vdc, error) {
		return org.GetVDCByName(g.VirtualDatacenter, true)
	})
	if err != nil {
		return nil, err
	}

	defaultComputePolicy := vdc.Vdc.DefaultComputePolicy
	if defaultComputePolicy == nil {
		return nil, fmt.Errorf("default compute policy not found")
	}

	computePolicy, err := safeVCDCall(ctx, g, "GetVdcComputePolicyById(computePolicy)", func() (*govcd.VdcComputePolicy, error) {
		return org.GetVdcComputePolicyById(defaultComputePolicy.ID)
	})
	if err != nil {
		return nil, fmt.Errorf("error getting compute policy: %w", err)
	}

	return computePolicy.VdcComputePolicy, nil
}

func (g *InstanceGroup) injectCredentials(ctx context.Context, vm *govcd.VM) error {
	if err := g.setCredentials(vm); err != nil {
		return err
	}
	return safeVCDCallVoid(ctx, g, "SetGuestCustomizationSection", func() error {
		_, err := vm.SetGuestCustomizationSection(vm.VM.GuestCustomizationSection)
		return err
	}, preserveVM(vm))
}

// setCredentials puts the group's static credentials in the VM's guest
// customization section, without sending it to vCD.
func (g *InstanceGroup) setCredentials(vm *govcd.VM) error {
	if !g.settings.UseStaticCredentials {
		return fmt.Errorf("dynamic credentials are not supported yet")
	}

	if g.settings.Password != "" {
		vm.VM.GuestCustomizationSection.Enabled = boolPointer(true)
		vm.VM.GuestCustomizationSection.AdminPassword = g.settings.Password
		vm.VM.GuestCustomizationSection.AdminPasswordEnabled = boolPointer(true)
		vm.VM.GuestCustomizationSection.AdminPasswordAuto = boolPointer(false)
		vm.VM.GuestCustomizationSection.ResetPasswordRequired = boolPointer(false)
	}

	if g.settings.Key != nil {
		priv, err := ssh.ParseRawPrivateKey(g.settings.Key)
		if err != nil {
			return fmt.Errorf("reading private key: %w", err)
		}
		var ok bool
		var key PrivPub
		key, ok = priv.(PrivPub)
		if !ok {
			return fmt.Errorf("key doesn't export PublicKey()")
		}

		sshPubKey, err := ssh.NewPublicKey(key.Public())
		if err != nil {
			return fmt.Errorf("generating ssh public key: %w", err)
		}

		var customizationScript string
		if strings.Contains(vm.VM.VmSpecSection.OsType, "windows") {
			customizationScript = windowsGuestCustomizationScript
		} else {
			customizationScript = linuxGuestCustomizationScript
		}

		templ := template.Must(template.New("script").Parse(customizationScript))
		var script bytes.Buffer
		err = templ.Execute(&script, map[string]string{
			"PublicKey": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPubKey))),
		})
		if err != nil {
			return err
		}

		vm.VM.GuestCustomizationSection.Enabled = boolPointer(true)
		vm.VM.GuestCustomizationSection.CustomizationScript = script.String()

	}
	return nil
}

func (g *InstanceGroup) waitForVMCreation(ctx context.Context, client *govcd.VCDClient, vapp *govcd.VApp) (*govcd.VM, error) {
	vm := govcd.NewVM(&client.Client)
	vm.VM.HREF = vapp.VApp.Children.VM[0].HREF
	if err := safeVCDCallVoid(ctx, g, "Refresh VM(waitCreate)", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	for {
		status, err := safeVCDCall(ctx, g, "GetStatus(waitCreate)", func() (string, error) {
			return vm.GetStatus()
		}, preserveVM(vm))
		if err != nil {
			return nil, err
		}
		if status == "POWERED_OFF" {
			break
		}
		if err := sleepContext(ctx, 5*time.Second); err != nil {
			return nil, err
		}
	}

	for {
		if err := safeVCDCallVoid(ctx, g, "Refresh vApp(waitCreate)", func() error {
			return vapp.Refresh()
		}, preserveVApp(vapp)); err != nil {
			return nil, err
		}
		if vapp.VApp.Tasks == nil {
			break
		}
		if err := sleepContext(ctx, 5*time.Second); err != nil {
			return nil, err
		}
	}
	// let's give this old chap some time
	if err := sleepContext(ctx, 15*time.Second); err != nil {
		return nil, err
	}

	if vm.VM.VmSpecSection == nil {
		return nil, fmt.Errorf("VM spec section not found")
	}

	if err := safeVCDCallVoid(ctx, g, "Refresh VM(waitCreate final)", func() error {
		return vm.Refresh()
	}, preserveVM(vm)); err != nil {
		return nil, err
	}

	return vm, nil
}

func (g *InstanceGroup) waitForTasksCompletion(ctx context.Context, vapp *govcd.VApp, vm *govcd.VM) error {
	// Helper function to check if there are any running tasks
	hasRunningTasks := func(tasks *types.TasksInProgress) bool {
		if tasks == nil || len(tasks.Task) == 0 {
			return false
		}

		for _, task := range tasks.Task {
			if task.Status != "success" && task.Status != "error" && task.Status != "aborted" {
				return true
			}
		}
		return false
	}

	// Main loop
	for hasRunningTasks(vapp.VApp.Tasks) || hasRunningTasks(vm.VM.Tasks) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			if err := safeVCDCallVoid(ctx, g, "Refresh vApp(waitTasks)", func() error {
				return vapp.Refresh()
			}, preserveVApp(vapp)); err != nil {
				return err
			}
			if err := safeVCDCallVoid(ctx, g, "Refresh VM(waitTasks)", func() error {
				return vm.Refresh()
			}, preserveVM(vm)); err != nil {
				return err
			}
		}
	}

	return nil
}

func (g *InstanceGroup) getVCDClient() (*govcd.VCDClient, error) {
	g.clientMu.RLock()
	if g.vcdClient != nil && !g.sessionExpired() {
		client := g.vcdClient
		g.clientMu.RUnlock()
		return client, nil
	}
	g.clientMu.RUnlock()
	g.clientMu.Lock()
	defer g.clientMu.Unlock()
	if g.vcdClient == nil {
		client, err := newVCDClient(*g.parsedURL, g.Org, g.Token, false)
		if err != nil {
			return nil, err
		}
		g.vcdClient = client
		g.lastAuthenticated = time.Now()
		g.authGeneration++
	} else if g.sessionExpired() {
		if err := g.authenticateLocked(); err != nil {
			return nil, err
		}
	}
	return g.vcdClient, nil
}

func newVCDClient(apiURL url.URL, org string, token string, insecure bool) (*govcd.VCDClient, error) {
	client := &govcd.VCDClient{
		Client: govcd.Client{
			VCDHREF:    apiURL,
			APIVersion: vcdAPIVersion,
			Http: http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{
						InsecureSkipVerify: insecure,
					},
					Proxy:               http.ProxyFromEnvironment,
					TLSHandshakeTimeout: 120 * time.Second,
				},
				Timeout: 600 * time.Second,
			},
			MaxRetryTimeout: 60,
		},
	}

	if err := setVCDToken(client, org, token); err != nil {
		return nil, err
	}
	return client, nil
}

func vmRequiresTPM(vm *govcd.VM) bool {
	if strings.Contains(strings.ToLower(vm.VM.VmSpecSection.OsType), "windows11") {
		return true
	}

	return false
}

func (g *InstanceGroup) changeVMTpm(ctx context.Context, client *govcd.VCDClient, vm *govcd.VM, tpmPresent bool) (*govcd.Task, error) {
	trustedPlatformModuleEdit := &trustedPlatformModuleEdit{
		Xmlns:      types.XMLNamespaceVCloud,
		TpmPresent: tpmPresent,
	}

	task, err := safeVCDCall(ctx, g, "ExecuteTaskRequest(TPM)", func() (govcd.Task, error) {
		return client.Client.ExecuteTaskRequest(
			vm.VM.HREF+"/action/editTrustedPlatformModule",
			http.MethodPost,
			"application/vnd.vmware.vcloud.TpmSection+xml",
			"error changing TPM for VM: %s",
			trustedPlatformModuleEdit,
		)
	})
	if err != nil {
		return nil, errCouldNotExecuteTaskRequest
	}

	return &task, nil
}

// enableNestedVirtualization exposes hardware-assisted CPU virtualization to
// the guest. vCD only accepts it while the VM is powered off.
func (g *InstanceGroup) enableNestedVirtualization(ctx context.Context, vm *govcd.VM) error {
	task, err := safeVCDCall(ctx, g, "ToggleHardwareVirtualization", func() (govcd.Task, error) {
		return vm.ToggleHardwareVirtualization(true)
	}, preserveVM(vm))
	if err != nil {
		return fmt.Errorf("enabling nested virtualization: %w", err)
	}

	return g.waitTaskCompletion(ctx, &task)
}

// getPrimaryIPAddress gets the primary IP address of the VM.
func getPrimaryIPAddress(vm *govcd.VM) (string, error) {
	if vm.VM.NetworkConnectionSection == nil {
		return "", fmt.Errorf("network connection section not found")
	}

	networks := vm.VM.NetworkConnectionSection.NetworkConnection
	for _, n := range networks {
		if n.IsConnected && n.IPAddress != "" {
			return n.IPAddress, nil
		}
	}

	return "", fmt.Errorf("no primary IP address found")
}
