package vcd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
)

const reconfigureTestPassword = "reconfigure-secret-1"

type reconfigureFixture struct {
	*sessionFixture
	vm            *govcd.VM
	taskStatus    string
	reject        bool
	rejectFirst   bool
	rejectMessage string
	// failTasks makes the tasks of the first requests end in error.
	failTasks int
	// loseResponse applies the first request but answers it with a 502.
	loseResponse bool

	mu     sync.Mutex
	bodies []string
	diskMB int64
	puts   int
}

// newReconfigureFixture is a fake vCD with one VM of 1 CPU, 1024 MB and disks
// of 20 and 5 GB, and a group that wants 4 CPUs, 4096 MB and a 40 GB disk.
func newReconfigureFixture(t *testing.T) *reconfigureFixture {
	t.Helper()
	f := &reconfigureFixture{sessionFixture: newSessionFixture(t), taskStatus: "success", diskMB: 20480}
	f.handle = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/api/vm/1/action/reconfigureVm" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.bodies = append(f.bodies, string(body))
			first := len(f.bodies) == 1
			if first && f.loseResponse {
				f.diskMB = 40960
			}
			f.mu.Unlock()
			if first && f.loseResponse {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return true
			}
			if f.reject || (first && f.rejectFirst) {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `<Error majorErrorCode="403" message="%s"/>`, f.rejectMessage)
				return true
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `<Task href="http://%s/api/task/9" status="running"/>`, r.Host)
		case strings.HasSuffix(r.URL.Path, "/guestCustomizationSection"):
			f.mu.Lock()
			f.puts++
			f.mu.Unlock()
			http.Error(w, "unexpected", http.StatusBadRequest)
		case r.URL.Path == "/api/task/9":
			status := f.taskStatus
			f.mu.Lock()
			if len(f.bodies) <= f.failTasks {
				status = "error"
			}
			f.mu.Unlock()
			fmt.Fprintf(w, `<Task href="http://%s/api/task/9" status="%s"/>`, r.Host, status)
		case r.URL.Path == "/api/vm/1":
			f.mu.Lock()
			defer f.mu.Unlock()
			fmt.Fprintf(w, `<Vm name="vm" href="http://%s/api/vm/1" status="8"><GuestCustomizationSection><ComputerName>vm</ComputerName></GuestCustomizationSection><VmSpecSection><OsType>debian12_64Guest</OsType><NumCpus>1</NumCpus><NumCoresPerSocket>1</NumCoresPerSocket><MemoryResourceMb><Configured>1024</Configured></MemoryResourceMb><DiskSection><DiskSettings><DiskId>2000</DiskId><SizeMb>%d</SizeMb></DiskSettings></DiskSection></VmSpecSection></Vm>`, r.Host, f.diskMB)
		default:
			return false
		}
		return true
	}
	f.g.CPUCount, f.g.CoresPerSocket, f.g.MemoryMB, f.g.DiskSizeGB = 4, 2, 4096, 40
	f.g.settings.UseStaticCredentials = true
	f.g.settings.Password = reconfigureTestPassword

	one := 1
	f.vm = govcd.NewVM(&f.g.vcdClient.Client)
	f.vm.VM.HREF = f.server.URL + "/api/vm/1"
	f.vm.VM.Name = "vm"
	f.vm.VM.GuestCustomizationSection = &types.GuestCustomizationSection{ComputerName: "vm"}
	f.vm.VM.VmSpecSection = &types.VmSpecSection{
		OsType:            "debian12_64Guest",
		NumCpus:           &one,
		NumCoresPerSocket: &one,
		MemoryResourceMb:  &types.MemoryResourceMb{Configured: 1024},
		DiskSection: &types.DiskSection{DiskSettings: []*types.DiskSettings{
			{DiskId: "2000", SizeMb: 20480},
			{DiskId: "2001", SizeMb: 5120},
		}},
	}
	return f
}

func (f *reconfigureFixture) run(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return f.g.reconfigureVM(ctx, f.g.vcdClient, f.vm, vmSize{f.g.CPUCount, f.g.CoresPerSocket, f.g.MemoryMB})
}

// body returns the only reconfigure request sent.
func (f *reconfigureFixture) body(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.bodies, 1)
	require.Zero(t, f.puts, "credentials must not be sent separately")
	return f.bodies[0]
}

func TestReconfigure_SendsOneRequest(t *testing.T) {
	f := newReconfigureFixture(t)
	require.NoError(t, f.run(t))
	body := f.body(t)

	var sent struct {
		XMLName xml.Name `xml:"Vm"`
		Name    string   `xml:"name,attr"`
		Spec    struct {
			Modified bool  `xml:"Modified,attr"`
			CPUs     int   `xml:"NumCpus"`
			Cores    int   `xml:"NumCoresPerSocket"`
			Memory   int64 `xml:"MemoryResourceMb>Configured"`
			Disks    []struct {
				SizeMb int64
			} `xml:"DiskSection>DiskSettings"`
		} `xml:"VmSpecSection"`
	}
	require.NoError(t, xml.Unmarshal([]byte(body), &sent))
	require.Equal(t, "vm", sent.Name)
	require.True(t, sent.Spec.Modified)
	require.Equal(t, 4, sent.Spec.CPUs)
	require.Equal(t, 2, sent.Spec.Cores)
	require.Equal(t, int64(4096), sent.Spec.Memory)
	require.Len(t, sent.Spec.Disks, 2)
	require.Equal(t, int64(40960), sent.Spec.Disks[0].SizeMb)
	require.Equal(t, int64(5120), sent.Spec.Disks[1].SizeMb)

	customization := strings.Index(body, "<GuestCustomizationSection")
	require.Positive(t, customization)
	require.Less(t, customization, strings.Index(body, "<VmSpecSection"), "vCD was only seen to accept this order")
}

func TestReconfigure_DiskLargeEnough(t *testing.T) {
	f := newReconfigureFixture(t)
	f.g.DiskSizeGB = 20
	require.NoError(t, f.run(t))
	require.NotContains(t, f.body(t), "<DiskSection")
}

func testRSAKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestReconfigure_PasswordAndKey(t *testing.T) {
	f := newReconfigureFixture(t)
	f.g.settings.Key = testRSAKey(t)
	require.NoError(t, f.run(t))
	body := f.body(t)
	require.Contains(t, body, "<AdminPassword>"+reconfigureTestPassword+"</AdminPassword>")
	require.Contains(t, body, "ssh-rsa ")
}

func TestReconfigure_TaskError(t *testing.T) {
	f := newReconfigureFixture(t)
	f.taskStatus = "error"
	err := f.run(t)
	require.ErrorContains(t, err, "reconfiguring VM")
	require.ErrorContains(t, err, "ended with status error", "the cause is kept when the create runs out of time")
}

func TestReconfigure_RetriesFailedTask(t *testing.T) {
	f := newReconfigureFixture(t)
	f.failTasks = 1
	require.NoError(t, f.run(t))
	require.Len(t, f.bodies, 2)
	require.Contains(t, f.bodies[1], "<SizeMb>40960</SizeMb>")
	require.Contains(t, f.bodies[1], reconfigureTestPassword)
}

// A lost response must not make the retry ask for a disk change already made.
func TestReconfigure_RetryAfterLostResponse(t *testing.T) {
	f := newReconfigureFixture(t)
	f.loseResponse = true
	require.NoError(t, f.run(t))
	require.Len(t, f.bodies, 2)
	require.Contains(t, f.bodies[0], "<DiskSection")
	require.NotContains(t, f.bodies[1], "<DiskSection")
}

func TestReconfigure_PermanentErrorIsNotRetried(t *testing.T) {
	f := newReconfigureFixture(t)
	f.reject, f.rejectMessage = true, "exceed the VDC's storage quota"
	require.ErrorContains(t, f.run(t), "storage quota")
	require.Len(t, f.bodies, 1)
}

// vCD gives this error while another task still holds the VM.
func TestReconfigure_RetriesWhileVMIsHeld(t *testing.T) {
	f := newReconfigureFixture(t)
	f.rejectFirst = true
	f.rejectMessage = "Unable to perform this action. Contact your cloud administrator."
	require.NoError(t, f.run(t))
	require.Len(t, f.bodies, 2)
}

func TestReconfigure_RenewsSession(t *testing.T) {
	f := newReconfigureFixture(t)
	f.validToken.Store("expired")
	require.NoError(t, f.run(t))
	require.Len(t, f.bodies, 1)
	require.Equal(t, int32(2), f.exchanges.Load())
}

func TestReconfigure_MissingSections(t *testing.T) {
	for name, tc := range map[string]struct {
		remove func(*types.Vm)
		want   error
	}{
		"guest customization": {remove: func(vm *types.Vm) { vm.GuestCustomizationSection = nil }},
		"spec":                {remove: func(vm *types.Vm) { vm.VmSpecSection = nil }},
		"memory":              {remove: func(vm *types.Vm) { vm.VmSpecSection.MemoryResourceMb = nil }},
		"disk section":        {remove: func(vm *types.Vm) { vm.VmSpecSection.DiskSection = nil }, want: errDiskSectionNotFound},
		"no disks":            {remove: func(vm *types.Vm) { vm.VmSpecSection.DiskSection.DiskSettings = nil }, want: errDiskSectionNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReconfigureFixture(t)
			tc.remove(f.vm.VM)
			err := f.run(t)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.Empty(t, f.bodies)
		})
	}
}

func TestReconfigure_DoesNotLogPassword(t *testing.T) {
	for name, setup := range map[string]func(*reconfigureFixture){
		"success":    func(*reconfigureFixture) {},
		"task error": func(f *reconfigureFixture) { f.taskStatus = "error" },
		"rejected":   func(f *reconfigureFixture) { f.reject = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newReconfigureFixture(t)
			setup(f)
			var logs bytes.Buffer
			f.g.log = hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: &logs})
			err := f.run(t)
			require.Equal(t, name != "success", err != nil)
			if f.reject {
				require.Contains(t, logs.String(), "ReconfigureVM", "a rejected request is logged")
			}
			require.NotContains(t, logs.String(), reconfigureTestPassword)
			if err != nil {
				require.NotContains(t, err.Error(), reconfigureTestPassword)
			}
		})
	}
}
