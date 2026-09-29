package vcd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"golang.org/x/crypto/ssh"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hookGroup(t *testing.T, srv *testSSHServer) *InstanceGroup {
	t.Helper()
	g := &InstanceGroup{log: testLogger(), InstanceGroupName: t.Name()}
	g.settings.Password = "pw"
	g.settings.ProtocolPort = srv.port
	return g
}

// counterValue reads a counter from the default registry whose labels include all of want.
func counterValue(t *testing.T, name string, want map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	metrics:
		for _, m := range family.GetMetric() {
			have := map[string]string{}
			for _, l := range m.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			for k, v := range want {
				if have[k] != v {
					continue metrics
				}
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

func TestRemoteScript_RunsScriptOnStdinWithEnv(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set("hello\n", 0, 0)
	g := hookGroup(t, srv)

	out, err := g.runRemoteScript(context.Background(), srv.host, "echo hello", map[string]string{"FLEETING_HOOK": "before_ready"})
	require.NoError(t, err)
	assert.Equal(t, "hello\n", out)
	cmds, stdins := srv.calls()
	require.Len(t, cmds, 1)
	assert.Equal(t, "sh -s", cmds[0])
	assert.Equal(t, "export FLEETING_HOOK='before_ready'\necho hello\n", stdins[0])
}

func TestRemoteScript_QuotesEnvValues(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	_, err := g.runRemoteScript(context.Background(), srv.host, "true", map[string]string{"FLEETING_VAPP_NAME": "it's"})
	require.NoError(t, err)
	_, stdins := srv.calls()
	assert.Contains(t, stdins[0], `export FLEETING_VAPP_NAME='it'\''s'`)
}

func TestRemoteScript_WindowsSendsBootstrapAndPayload(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.settings.OS = "windows"
	script := "Write-Output hi\nif ($true) {\n  exit 3\n}"
	_, err := g.runRemoteScript(context.Background(), srv.host, script, map[string]string{"FLEETING_VM_NAME": "o'neil \"x\""})
	require.NoError(t, err)
	cmds, stdins := srv.calls()
	require.Len(t, cmds, 1)
	assert.Equal(t, windowsHookBootstrap, cmds[0], "the bootstrap is the command; the default shell is PowerShell")

	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(stdins[0]))
	require.NoError(t, err, "stdin is one base64 line")
	var payload struct {
		Env    map[string]string `json:"env"`
		Script string            `json:"script"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	assert.Equal(t, script, payload.Script)
	assert.Equal(t, map[string]string{"FLEETING_VM_NAME": "o'neil \"x\""}, payload.Env)
}

func TestRemoteScript_SafeWithUnsynchronizedWriter(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set("line one\nline two\n", 0, 0)
	g := hookGroup(t, srv)
	cfg, err := g.sshClientConfig()
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		client, err := ssh.Dial("tcp", net.JoinHostPort(srv.host, strconv.Itoa(srv.port)), cfg)
		require.NoError(t, err)
		var out bytes.Buffer // stdout and stderr are copied concurrently
		require.NoError(t, runSessionScript(client, "true", "", &out))
		client.Close()
		require.Equal(t, "line one\nline two\n", out.String(), "run %d", i)
	}
}

func TestRemoteScript_NonZeroExitIsError(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set("docker not running\n", 3, 0)
	g := hookGroup(t, srv)
	out, err := g.runRemoteScript(context.Background(), srv.host, "exit 3", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 3")
	assert.Equal(t, "docker not running\n", out)
}

func TestRemoteScript_KeepsTailOfLongOutput(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set(strings.Repeat("a", 10000)+"END", 0, 0)
	g := hookGroup(t, srv)
	out, err := g.runRemoteScript(context.Background(), srv.host, "true", nil)
	require.NoError(t, err)
	assert.Len(t, out, 4096)
	assert.True(t, strings.HasSuffix(out, "END"))
}

func TestHook_TimesOut(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set("", 0, 5*time.Second)
	g := hookGroup(t, srv)
	start := time.Now()
	err := g.runHook(context.Background(), hookBeforeDelete, "sleep 60", 100*time.Millisecond, hookTarget{vAppName: "v", ip: srv.host})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, 1.0, counterValue(t, "fleeting_vcd_hook_runs_total", map[string]string{"instance_group": t.Name(), "hook": hookBeforeDelete, "result": "failed"}))
}

func TestHook_BlankScriptDoesNothing(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	require.NoError(t, g.runHook(context.Background(), hookBeforeReady, "  \n", time.Minute, hookTarget{ip: srv.host}))
	cmds, _ := srv.calls()
	assert.Empty(t, cmds)
}

func TestHook_SetsFleetingEnv(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	require.NoError(t, g.runHook(context.Background(), hookBeforeReady, "true", time.Minute,
		hookTarget{vAppName: "runner-1", vmName: "vm-1", ip: srv.host}))
	_, stdins := srv.calls()
	for _, want := range []string{
		"export FLEETING_HOOK='before_ready'",
		"export FLEETING_INSTANCE_GROUP='" + t.Name() + "'",
		"export FLEETING_VAPP_NAME='runner-1'",
		"export FLEETING_VM_NAME='vm-1'",
		"export FLEETING_IP='" + srv.host + "'",
	} {
		assert.Contains(t, stdins[0], want)
	}
	assert.Equal(t, 1.0, counterValue(t, "fleeting_vcd_hook_runs_total", map[string]string{"instance_group": t.Name(), "hook": hookBeforeReady, "result": "ok"}))
}

func TestHook_NoCredentialsSkips(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.settings.Password = ""
	require.NoError(t, g.runHook(context.Background(), hookBeforeReady, "true", time.Minute, hookTarget{ip: srv.host}))
	cmds, _ := srv.calls()
	assert.Empty(t, cmds)
	assert.Equal(t, 1.0, counterValue(t, "fleeting_vcd_hook_runs_total", map[string]string{"instance_group": t.Name(), "hook": hookBeforeReady, "result": "skipped"}))
}

func TestConfig_HookTimeouts(t *testing.T) {
	g := &InstanceGroup{}
	require.NoError(t, g.populate())
	assert.Equal(t, defaultBeforeReadyTimeout, g.beforeReadyTimeout)
	assert.Equal(t, defaultBeforeDeleteTimeout, g.beforeDeleteTimeout)

	g = &InstanceGroup{BeforeReadyTimeout: "90s", BeforeDeleteTimeout: "10s"}
	require.NoError(t, g.populate())
	assert.Equal(t, 90*time.Second, g.beforeReadyTimeout)
	assert.Equal(t, 10*time.Second, g.beforeDeleteTimeout)

	for _, bad := range []string{"0s", "-1s", "soon"} {
		require.Error(t, (&InstanceGroup{BeforeReadyTimeout: bad}).populate(), bad)
		require.Error(t, (&InstanceGroup{BeforeDeleteTimeout: bad}).populate(), bad)
	}
}

func TestInstanceGroupBeforeDelete_UsesKnownIP(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.BeforeDeleteScript = "drain"
	g.beforeDeleteTimeout = time.Minute
	g.vmAddress = func(string) (string, string, bool, error) {
		t.Fatal("address lookup not needed")
		return "", "", false, nil
	}

	g.beforeDelete(context.Background(), Instance{ID: "https://vcd/vapp-1", Name: "runner-1", VMName: "vm-1", IPAddress: srv.host})
	_, stdins := srv.calls()
	require.Len(t, stdins, 1)
	assert.Contains(t, stdins[0], "export FLEETING_HOOK='before_delete'")
}

func TestInstanceGroupBeforeDelete_LooksUpLeftoverAddress(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.BeforeDeleteScript = "drain"
	g.beforeDeleteTimeout = time.Minute
	g.vmAddress = func(href string) (string, string, bool, error) {
		assert.Equal(t, "https://vcd/vapp-1", href)
		return "vm-1", srv.host, true, nil
	}
	g.beforeDelete(context.Background(), Instance{ID: "https://vcd/vapp-1", Name: "runner-1", Leftover: true})
	_, stdins := srv.calls()
	require.Len(t, stdins, 1)
	assert.Contains(t, stdins[0], "export FLEETING_VM_NAME='vm-1'")
}

func TestInstanceGroupBeforeDelete_SkipsWhenVMNotPoweredOn(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.BeforeDeleteScript = "drain"
	g.beforeDeleteTimeout = time.Minute
	g.vmAddress = func(string) (string, string, bool, error) { return "vm-1", "10.0.0.9", false, nil }

	g.beforeDelete(context.Background(), Instance{ID: "https://vcd/vapp-1", Name: "runner-1", Leftover: true})
	cmds, _ := srv.calls()
	assert.Empty(t, cmds)
	assert.Equal(t, 1.0, counterValue(t, "fleeting_vcd_hook_runs_total", map[string]string{"instance_group": t.Name(), "hook": hookBeforeDelete, "result": "skipped"}))
}

func TestInstanceGroupBeforeDelete_BoundsSlowAddressLookup(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	g := hookGroup(t, srv)
	g.BeforeDeleteScript = "drain"
	g.beforeDeleteTimeout = 50 * time.Millisecond
	g.vmAddress = func(string) (string, string, bool, error) { time.Sleep(2 * time.Second); return "", "", true, nil }

	start := time.Now()
	g.beforeDelete(context.Background(), Instance{ID: "https://vcd/vapp-1", Leftover: true})
	assert.Less(t, time.Since(start), time.Second)
}

func TestInstanceGroupBeforeDelete_BlankScriptSkipsLookup(t *testing.T) {
	g := &InstanceGroup{log: testLogger(), InstanceGroupName: t.Name()}
	g.vmAddress = func(string) (string, string, bool, error) {
		t.Fatal("no lookup without a script")
		return "", "", false, nil
	}
	g.beforeDelete(context.Background(), Instance{ID: "https://vcd/vapp-1"})
}

func TestRemoteScript_ReturnsAfterExitWhenBackgroundProcessHoldsOutput(t *testing.T) {
	srv := newTestSSHServer(t, "pw")
	srv.set("started\n", 0, 0)
	srv.mu.Lock()
	srv.holdOpen = 10 * time.Second
	srv.mu.Unlock()
	g := hookGroup(t, srv)

	start := time.Now()
	out, err := g.runRemoteScript(context.Background(), srv.host, "nohup agent &", nil)
	require.NoError(t, err, "the script exited 0; a leftover process holding stdout must not fail it")
	assert.Equal(t, "started\n", out)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestConfig_HooksAllowedOnWindows(t *testing.T) {
	g := &InstanceGroup{Name: "n", StrURL: "https://vcd/api", Org: "o", Token: "t", VirtualDatacenter: "v", Network: "n",
		IPAllocationMode: "DHCP", InstanceGroupName: "g", VAppNamePrefix: "p", Catalog: "c", Template: "t",
		StorageProfile: "s", CPUCount: 1, CoresPerSocket: 1, MemoryMB: 512}
	g.settings.OS = "windows"
	g.BeforeReadyScript = "Write-Output hi"
	g.BeforeDeleteScript = "Write-Output bye"
	require.NoError(t, g.validate())
}
