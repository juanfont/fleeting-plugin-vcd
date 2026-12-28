package vcd

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
)

const (
	clonedVMSections = `<GuestCustomizationSection><ComputerName>vm</ComputerName></GuestCustomizationSection>` +
		`<VmSpecSection><MemoryResourceMb><Configured>1024</Configured></MemoryResourceMb>` +
		`<DiskSection><DiskSettings><SizeMb>20480</SizeMb></DiskSettings></DiskSection></VmSpecSection>`
	runningTask  = `<Tasks><Task status="running"/></Tasks>`
	finishedTask = `<Tasks><Task status="success"/></Tasks>`
)

// waitForFakeVM runs waitForVMCreation against a VM and vApp whose content
// depends on how often the VM has been read before.
func waitForFakeVM(t *testing.T, vm func(read int) (status int, body string), vapp func(read int) string) (*govcd.VM, int, error) {
	t.Helper()
	f := newSessionFixture(t)
	var vmReads, vappReads atomic.Int32
	f.handle = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/vm/1":
			status, body := vm(int(vmReads.Add(1)))
			fmt.Fprintf(w, `<Vm name="vm" href="http://%s/api/vm/1" status="%d">%s</Vm>`, r.Host, status, body)
		case "/api/vApp/1":
			fmt.Fprintf(w, `<VApp name="vapp" href="http://%s/api/vApp/1" status="8">%s</VApp>`, r.Host, vapp(int(vappReads.Add(1))))
		default:
			return false
		}
		return true
	}
	parent := govcd.NewVApp(&f.g.vcdClient.Client)
	parent.VApp.HREF = f.server.URL + "/api/vApp/1"
	parent.VApp.Children = &types.VAppChildren{VM: []*types.Vm{{HREF: f.server.URL + "/api/vm/1"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	got, err := f.g.waitForVMCreation(ctx, f.g.vcdClient, parent)
	return got, int(vmReads.Load()), err
}

func readyVM(int) (int, string) { return 8, clonedVMSections }
func idleVApp(int) string       { return "" }

func TestWaitForVMCreation_ReadyVMIsNotDelayed(t *testing.T) {
	start := time.Now()
	vm, _, err := waitForFakeVM(t, readyVM, func(int) string { return finishedTask })
	require.NoError(t, err)
	require.NotNil(t, vm.VM.VmSpecSection)
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestWaitForVMCreation_WaitsUntilReady(t *testing.T) {
	for name, tc := range map[string]struct {
		vm   func(int) (int, string)
		vapp func(int) string
	}{
		"not powered off yet": {vapp: idleVApp, vm: func(read int) (int, string) {
			if read < 3 {
				return 0, clonedVMSections
			}
			return 8, clonedVMSections
		}},
		"task on the VM": {vapp: idleVApp, vm: func(read int) (int, string) {
			if read < 3 {
				return 8, runningTask + clonedVMSections
			}
			return 8, clonedVMSections
		}},
		"task on the vApp": {vm: readyVM, vapp: func(read int) string {
			if read < 3 {
				return runningTask
			}
			return ""
		}},
		"settings not there yet": {vapp: idleVApp, vm: func(read int) (int, string) {
			if read < 3 {
				return 8, ""
			}
			return 8, clonedVMSections
		}},
	} {
		t.Run(name, func(t *testing.T) {
			vm, reads, err := waitForFakeVM(t, tc.vm, tc.vapp)
			require.NoError(t, err)
			require.GreaterOrEqual(t, reads, 3)
			require.NotNil(t, vm.VM.VmSpecSection)
		})
	}
}

func TestWaitForVMCreation_GivesUpOnMissingSettings(t *testing.T) {
	previous := vmSectionsTimeout
	vmSectionsTimeout = time.Second
	t.Cleanup(func() { vmSectionsTimeout = previous })
	_, _, err := waitForFakeVM(t, func(int) (int, string) {
		return 8, `<GuestCustomizationSection/><VmSpecSection><MemoryResourceMb/></VmSpecSection>`
	}, idleVApp)
	require.ErrorIs(t, err, errDiskSectionNotFound)
}
