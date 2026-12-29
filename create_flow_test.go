package vcd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const sizingPolicies = `{"id":"urn:vcloud:vdcComputePolicy:big","name":"big","isSizingOnly":true,"cpuCount":8,"coresPerSocket":4,"memory":4096},` +
	`{"id":"urn:vcloud:vdcComputePolicy:fits","name":"fits","isSizingOnly":true,"cpuCount":4,"coresPerSocket":2,"memory":4096},` +
	`{"id":"urn:vcloud:vdcComputePolicy:nosize","name":"nosize","isSizingOnly":true},` +
	`{"id":"urn:vcloud:vdcComputePolicy:gpu","name":"gpu","isSizingOnly":false,"cpuCount":4,"coresPerSocket":2,"memory":4096}`

// createFixture is a fake vCD that clones and changes one VM. A clone gets its CPU
// and memory from the sizing policy, or else the template.
type createFixture struct {
	*lookupFixture
	failLists    int // policy listings to answer with an error
	policyLists  int
	ignoreResize bool
	ignoreDisk   bool // the clone keeps the template's disk size
	ignoreCreds  bool // the clone keeps the template's guest customization
	templateVM   string

	mu                       sync.Mutex
	compose, clones, changes []string
	powerOns                 int
	cpus, cores              int
	memory, disk             int
	customization            string
	sizeAtPower              string
}

// newCreateFixture wants 4 CPUs, 2 cores per socket, 4096 MB and a 40 GB disk;
// the template has 1 CPU, 1024 MB and 20 GB.
func newCreateFixture(t *testing.T) *createFixture {
	t.Helper()
	f := &createFixture{lookupFixture: newLookupFixture(t), templateVM: templateVMXML}
	f.g.CPUCount, f.g.CoresPerSocket, f.g.MemoryMB, f.g.DiskSizeGB = 4, 2, 4096, 40
	f.g.IPAllocationMode, f.g.VAppNamePrefix = "POOL", "runner"
	f.g.settings.UseStaticCredentials = true
	f.g.settings.Password = reconfigureTestPassword
	lookups := f.handle
	f.handle = func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		base := "http://" + r.Host
		body := ""
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		task := func(id string) {
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `<Task href="%s/api/task/%s" status="running"/>`, base, id)
		}
		vapp := func() {
			children := ""
			if f.cpus != 0 {
				children = fmt.Sprintf(`<Children><Vm name="vm" href="%s/api/vm/9" status="8"/></Children>`, base)
			}
			fmt.Fprintf(w, `<VApp name="runner-x" href="%s/api/vApp/9" status="8">%s</VApp>`, base, children)
		}
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/computePolicies"):
			w.Header().Set("Content-Type", "application/json")
			f.policyLists++
			if f.policyLists <= f.failLists {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"try again"}`)
				return true
			}
			fmt.Fprintf(w, `{"resultTotal":4,"pageCount":1,"page":1,"pageSize":128,"values":[%s]}`, sizingPolicies)
		case p == "/api/vAppTemplate/1":
			fmt.Fprintf(w, `<VAppTemplate name="template" status="8" href="%s%s"><Children><Vm name="tvm" href="%s/api/vAppTemplate/vm-1"/></Children></VAppTemplate>`, base, p, base)
		case p == "/api/vAppTemplate/vm-1":
			fmt.Fprint(w, f.templateVM)
		case p == "/api/vdc/1/action/composeVApp":
			f.compose = append(f.compose, body)
			f.cpus = 0
			w.WriteHeader(http.StatusCreated)
			vapp()
		case p == "/api/vApp/9/action/recomposeVApp":
			f.clones = append(f.clones, body)
			f.cpus, f.cores, f.memory, f.disk = 1, 1, 1024, 20480
			if strings.Contains(body, "vdcComputePolicy:fits") {
				f.cpus, f.cores, f.memory = 4, 2, 4096
			}
			if m := regexp.MustCompile(`capacity="(\d+)"`).FindStringSubmatch(body); m != nil && !f.ignoreDisk {
				fmt.Sscan(m[1], &f.disk)
			}
			f.customization = ""
			if !f.ignoreCreds {
				f.customization = innerXML(body, "GuestCustomizationSection")
			}
			task("1")
		case p == "/api/vm/9/action/reconfigureVm":
			f.changes = append(f.changes, body)
			if !f.ignoreResize {
				f.cpus, f.cores, f.memory, f.disk = 4, 2, 4096, 40960
			}
			f.customization = innerXML(body, "GuestCustomizationSection")
			task("1")
		case p == "/api/vm/9/power/action/powerOn":
			f.powerOns++
			f.sizeAtPower = fmt.Sprint(f.cpus, f.cores, f.memory, f.disk)
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `<Error majorErrorCode="400" message="Unable to perform this action"/>`)
		case p == "/api/vm/9":
			fmt.Fprintf(w, `<Vm name="vm" href="%s/api/vm/9" status="8"><NetworkConnectionSection><PrimaryNetworkConnectionIndex>0</PrimaryNetworkConnectionIndex><NetworkConnection network="network"><NetworkConnectionIndex>0</NetworkConnectionIndex><IsConnected>true</IsConnected><IpAddress>192.0.2.1</IpAddress></NetworkConnection></NetworkConnectionSection>`+
				`<GuestCustomizationSection>%s</GuestCustomizationSection><VmSpecSection><OsType>debian12_64Guest</OsType><NumCpus>%d</NumCpus><NumCoresPerSocket>%d</NumCoresPerSocket><MemoryResourceMb><Configured>%d</Configured></MemoryResourceMb><DiskSection><DiskSettings><DiskId>2000</DiskId><SizeMb>%d</SizeMb></DiskSettings></DiskSection></VmSpecSection></Vm>`,
				base, f.customization, f.cpus, f.cores, f.memory, f.disk)
		case p == "/api/vApp/9":
			vapp()
		case strings.HasPrefix(p, "/api/vApp/9/metadata"):
			task("1")
		default:
			if r.Method != http.MethodGet {
				http.Error(w, "unexpected "+r.Method+" "+p, http.StatusTeapot)
				return true
			}
			return lookups(w, r)
		}
		return true
	}
	return f
}

const templateVMXML = `<VAppTemplate xmlns="http://www.vmware.com/vcloud/v1.5" xmlns:ovf="http://schemas.dmtf.org/ovf/envelope/1" xmlns:rasd="urn:rasd" xmlns:vmw="urn:vmw" name="tvm">
<GuestCustomizationSection href="http://vcd.invalid/x"><ovf:Info>i</ovf:Info><Enabled>false</Enabled><ChangeSid>true</ChangeSid><VirtualMachineId>template-id</VirtualMachineId><ComputerName>VM-001</ComputerName></GuestCustomizationSection>
<ovf:VirtualHardwareSection xmlns:ns10="http://www.vmware.com/vcloud/v1.5" ns10:href="http://vcd.invalid/y"><ovf:Info>hw</ovf:Info>
<ovf:Item><rasd:InstanceID>1</rasd:InstanceID><rasd:ResourceType>10</rasd:ResourceType></ovf:Item>
<ovf:Item><rasd:HostResource ns10:capacity="20480"></rasd:HostResource><rasd:InstanceID>2000</rasd:InstanceID><rasd:ResourceType>17</rasd:ResourceType><rasd:VirtualQuantity>21474836480</rasd:VirtualQuantity></ovf:Item>
<ovf:Item><rasd:HostResource ns10:capacity="5120"></rasd:HostResource><rasd:InstanceID>2001</rasd:InstanceID><rasd:ResourceType>17</rasd:ResourceType><rasd:VirtualQuantity>5368709120</rasd:VirtualQuantity></ovf:Item>
<ovf:Item><rasd:ElementName>1 virtual CPU(s)</rasd:ElementName><rasd:ResourceType>3</rasd:ResourceType><rasd:VirtualQuantity>1</rasd:VirtualQuantity><vmw:CoresPerSocket ovf:required="false">1</vmw:CoresPerSocket></ovf:Item>
<ovf:Item><rasd:ElementName>1024 MB of memory</rasd:ElementName><rasd:ResourceType>4</rasd:ResourceType><rasd:VirtualQuantity>1024</rasd:VirtualQuantity></ovf:Item>
<Link href="http://vcd.invalid/z"/></ovf:VirtualHardwareSection>
<VmSpecSection><OsType>debian12_64Guest</OsType><NumCpus>1</NumCpus><NumCoresPerSocket>1</NumCoresPerSocket><MemoryResourceMb><Configured>1024</Configured></MemoryResourceMb><DiskSection><DiskSettings><SizeMb>20480</SizeMb></DiskSettings><DiskSettings><SizeMb>5120</SizeMb></DiskSettings></DiskSection></VmSpecSection>
</VAppTemplate>`

func innerXML(body, element string) string {
	m := regexp.MustCompile(`(?s)<` + element + `[^>]*>(.*)</` + element + `>`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return regexp.MustCompile(`<(/?)ovf:`).ReplaceAllString(m[1], "<${1}")
}

// usePolicy configures the group with a sizing policy instead of a size.
func (f *createFixture) usePolicy(name string) {
	f.g.SizingPolicy = name
	f.g.CPUCount, f.g.CoresPerSocket, f.g.MemoryMB = 0, 0, 0
}

// create runs createInstance up to the power-on, which the fake vCD refuses.
func (f *createFixture) create(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := f.g.createInstance(ctx)
	require.Error(t, err)
	return err
}

func TestCreate_SizingPolicyNeedsNoSettingsChange(t *testing.T) {
	f := newCreateFixture(t)
	f.usePolicy("fits")
	f.create(t)

	require.Len(t, f.compose, 1)
	require.Contains(t, f.compose[0], `networkName="network"`)
	require.Len(t, f.clones, 1)
	require.Contains(t, f.clones[0], "vdcComputePolicy:fits")
	require.Contains(t, f.clones[0], "<AdminPassword>"+reconfigureTestPassword+"</AdminPassword>")
	require.Contains(t, f.clones[0], `capacity="40960"`)
	require.Empty(t, f.changes)
	require.Equal(t, 1, f.powerOns)
	require.Equal(t, "4 2 4096 40960", f.sizeAtPower)
}

func TestCreate_ManualSizeIsSetInOneChange(t *testing.T) {
	f := newCreateFixture(t)
	f.create(t)

	require.Zero(t, f.policyLists, "a tenant without policies is never asked for them")
	require.Len(t, f.clones, 1)
	require.Contains(t, f.clones[0], "vdcComputePolicy:1", "the VDC's default policy")
	require.Len(t, f.changes, 1)
	require.Contains(t, f.changes[0], "<AdminPassword>"+reconfigureTestPassword+"</AdminPassword>")
	require.Contains(t, f.changes[0], "<NumCpus>4</NumCpus>")
	require.Contains(t, f.changes[0], "<NumCoresPerSocket>2</NumCoresPerSocket>")
	require.Contains(t, f.changes[0], "<Configured>4096</Configured>")
	require.NotContains(t, f.changes[0], "<DiskSettings>", "the clone has grown the disk")
	require.Equal(t, 1, f.powerOns)
	require.Equal(t, "4 2 4096 40960", f.sizeAtPower)
}

func TestCreate_CredentialsTheCloneDidNotSetAreSetAfterwards(t *testing.T) {
	for name, set := range map[string]func(*createFixture){
		"ignored by vCD":            func(f *createFixture) { f.ignoreCreds = true },
		"no customization template": func(f *createFixture) { f.templateVM = `<Vm name="tvm"/>` },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			f.usePolicy("fits")
			set(f)
			f.create(t)
			require.Len(t, f.changes, 1)
			require.Contains(t, f.customization, "<AdminPassword>"+reconfigureTestPassword+"</AdminPassword>")
			require.Equal(t, 1, f.powerOns)
		})
	}
}

func TestCreate_CloneKeepsTemplateCustomization(t *testing.T) {
	f := newCreateFixture(t)
	f.create(t)
	require.Contains(t, f.clones[0], "<ComputerName>VM-001</ComputerName>")
	require.Contains(t, f.clones[0], "<ChangeSid>true</ChangeSid>")
	require.NotContains(t, f.clones[0], "template-id")
	require.NotContains(t, f.clones[0], "vcd.invalid")
}

func TestCreate_KeyScriptIsSetByTheClone(t *testing.T) {
	f := newCreateFixture(t)
	f.usePolicy("fits")
	f.g.settings.Password = ""
	f.g.settings.Key = testRSAKey(t)
	f.create(t)
	require.Contains(t, f.clones[0], "authorized_keys")
	require.Empty(t, f.changes)
}

func TestCreate_CloneHardware(t *testing.T) {
	f := newCreateFixture(t)
	f.create(t)
	body := f.clones[0]
	require.Contains(t, body, `xmlns:rasd="urn:rasd"`)
	require.Contains(t, body, `xmlns:ns10=`)
	require.Contains(t, body, `capacity="5120"`, "only the first disk grows")
	require.Contains(t, body, fmt.Sprintf("<rasd:VirtualQuantity>%d<", int64(40)<<30))
	require.NotContains(t, body, "<rasd:ResourceType>10<", "the network comes from the network section")
	require.NotContains(t, body, "vcd.invalid")
}

func TestCreate_ReconfigureGrowsTheDiskIfTheCloneDidNot(t *testing.T) {
	for name, set := range map[string]func(*createFixture){
		"ignored by vCD":       func(f *createFixture) { f.ignoreDisk = true },
		"no hardware template": func(f *createFixture) { f.templateVM = `<Vm name="tvm"/>` },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			set(f)
			f.create(t)
			require.Len(t, f.changes, 1)
			require.Contains(t, f.changes[0], "<SizeMb>40960</SizeMb>")
			require.Equal(t, "4 2 4096 40960", f.sizeAtPower)
		})
	}
}

func TestCreate_DiskThatNeedNotGrowIsLeftAlone(t *testing.T) {
	f := newCreateFixture(t)
	f.g.DiskSizeGB = 0
	f.create(t)
	require.NotContains(t, f.clones[0], "VirtualHardwareSection")
	require.NotContains(t, f.changes[0], "<DiskSettings>")
}

func TestCreate_UnusablePolicyFailsBeforeCreatingAnything(t *testing.T) {
	for name, want := range map[string]string{
		"missing": `sizing policy "missing" is not assigned to the virtual datacenter (available: big, fits)`,
		"nosize":  "does not set CPU and memory",
		"gpu":     "not a sizing policy",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			f.usePolicy(name)
			require.ErrorContains(t, f.create(t), want)
			require.Empty(t, f.compose)
		})
	}
}

func TestCreate_PolicyListingIsRetried(t *testing.T) {
	f := newCreateFixture(t)
	f.usePolicy("fits")
	f.failLists = 1
	f.create(t)
	require.Equal(t, 1, f.powerOns)
	require.Equal(t, "4 2 4096 40960", f.sizeAtPower)
}

func TestCreate_WrongSizeIsNeverPoweredOn(t *testing.T) {
	f := newCreateFixture(t)
	f.ignoreResize, f.ignoreDisk = true, true
	err := f.create(t)
	require.ErrorIs(t, err, errSizeNotApplied)
	require.ErrorContains(t, err, "CPU, memory, disk")
	require.Zero(t, f.powerOns)
}

func TestCreate_DoesNotLogPassword(t *testing.T) {
	for name, policy := range map[string]string{"manual size": "", "sizing policy": "fits"} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			if policy != "" {
				f.usePolicy(policy)
			}
			var logs bytes.Buffer
			f.g.log = hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: &logs})
			err := f.create(t)
			require.Contains(t, logs.String(), "powering on VM")
			require.NotContains(t, logs.String(), reconfigureTestPassword)
			require.NotContains(t, err.Error(), reconfigureTestPassword)
		})
	}
}
