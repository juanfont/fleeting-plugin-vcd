package vcd

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// Windows integration tests run against VCD_WINDOWS_TEMPLATE (for example a
// Windows 11 template with OpenSSH, PowerShell as the default shell).

// windowsTestPassword cannot be baked into a template, so a successful login
// proves guest customization set it.
const windowsTestPassword = "Fleeting-Win-Test-2026!"

// windowsMarkerScript records the hook and vApp name on the VM.
const windowsMarkerScript = `Set-Content -Path C:\fleeting-before-ready -Value "$env:FLEETING_HOOK $env:FLEETING_VAPP_NAME"`

// windowsVerifyScript succeeds only on the VM the marker script ran on, and
// only when run as the before_delete hook.
const windowsVerifyScript = `if ($env:FLEETING_HOOK -ne 'before_delete') { exit 5 }
$marker = (Get-Content -Path C:\fleeting-before-ready -Raw).Trim()
if ($marker -ne "before_ready $env:FLEETING_VAPP_NAME") { Write-Output "marker was: $marker"; exit 6 }
Write-Output 'verified'`

func skipIfNoWindowsEnv(t *testing.T) {
	t.Helper()
	skipIfNoVCDEnv(t)
	if os.Getenv("VCD_WINDOWS_TEMPLATE") == "" {
		t.Skip("VCD_WINDOWS_TEMPLATE not set, skipping Windows integration test")
	}
}

func windowsTestGroup(ig *InstanceGroup) {
	ig.Template = os.Getenv("VCD_WINDOWS_TEMPLATE")
	ig.settings.OS = "windows"
	ig.settings.Password = windowsTestPassword
	ig.CPUCount, ig.CoresPerSocket, ig.MemoryMB = 2, 2, 8192
	ig.DiskSizeGB = 0 // keep the template's disk
	ig.CreateTimeout = "40m"
}

// TestWindowsInstanceGroup_BeforeReadyHook checks that a Windows VM is only
// reported running after the stability window and the before_ready script,
// that the script ran with the FLEETING_* variables, and that the password set
// by guest customization is the only one accepted.
func TestWindowsInstanceGroup_BeforeReadyHook(t *testing.T) {
	skipIfNoWindowsEnv(t)

	raw, ig := newTestInstanceGroupWith(t, windowsTestGroup, func(g *InstanceGroup) {
		g.BeforeReadyScript = windowsMarkerScript
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)
	inst := running[0]
	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeReady, "ok"))
	require.NotNil(t, inst.CreateStartedAt)
	require.NotNil(t, inst.CreateCompletedAt)
	assert.GreaterOrEqual(t, inst.CreateCompletedAt.Sub(*inst.CreateStartedAt),
		time.Duration(windowsStableChecks-1)*windowsStableInterval, "not ready before the stability window")

	out, err := raw.runRemoteScript(ctx, inst.IPAddress, `Get-Content -Path C:\fleeting-before-ready`, nil)
	require.NoError(t, err)
	assert.Equal(t, "before_ready "+inst.Name, strings.TrimSpace(out))

	cfg, err := raw.sshClientConfig()
	require.NoError(t, err)
	cfg.Auth = []ssh.AuthMethod{ssh.Password("definitely-not-the-password")}
	cfg.Timeout = 30 * time.Second
	_, err = ssh.Dial("tcp", net.JoinHostPort(inst.IPAddress, strconv.Itoa(raw.sshPort())), cfg)
	require.Error(t, err, "a wrong password must be refused, or logins prove nothing")
	assert.Contains(t, err.Error(), "unable to authenticate")

	ig.Decrease([]string{inst.ID})
	waitForNonDeletedCount(t, ctx, ig, 0)
}

// TestWindowsInstanceGroup_BeforeReadyFailure checks that a failing Windows
// script keeps the VM from being offered and leaves nothing behind.
func TestWindowsInstanceGroup_BeforeReadyFailure(t *testing.T) {
	skipIfNoWindowsEnv(t)

	raw, ig := newTestInstanceGroupWith(t, windowsTestGroup, func(g *InstanceGroup) {
		g.BeforeReadyScript = "Write-Output refusing\nexit 7"
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	ig.Increase(1)
	for hookRuns(t, raw, hookBeforeReady, "failed") < 1 {
		for _, inst := range ig.Instances() {
			require.NotEqual(t, PhaseRunning, inst.Phase, "a VM whose before_ready script failed must never be offered")
		}
		select {
		case <-ctx.Done():
			t.Fatal("before_ready script never ran")
		case <-time.After(10 * time.Second):
		}
	}

	require.NoError(t, ig.Shutdown(ctx))
	time.Sleep(30 * time.Second)
	vApps, _, err := raw.getInstancesInInstanceGroup(context.Background())
	require.NoError(t, err)
	assert.Empty(t, vApps, "the failed VM must be cleaned up")
}

// TestWindowsInstanceGroup_BeforeDeleteHook checks that the before_delete
// script runs on the right Windows VM with the FLEETING_* variables.
func TestWindowsInstanceGroup_BeforeDeleteHook(t *testing.T) {
	skipIfNoWindowsEnv(t)

	raw, ig := newTestInstanceGroupWith(t, windowsTestGroup, func(g *InstanceGroup) {
		g.BeforeReadyScript = windowsMarkerScript
		g.BeforeDeleteScript = windowsVerifyScript
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)
	ig.Decrease([]string{running[0].ID})
	waitForNonDeletedCount(t, ctx, ig, 0)

	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeDelete, "ok"))
	assert.Zero(t, hookRuns(t, raw, hookBeforeDelete, "failed"))
}

// TestWindowsInstanceGroup_BeforeDeleteOnLeftovers simulates a restart: the
// next reconciler finds the Windows VM as a leftover, looks up its address in
// vCD and runs before_delete on it before deleting it.
func TestWindowsInstanceGroup_BeforeDeleteOnLeftovers(t *testing.T) {
	skipIfNoWindowsEnv(t)

	raw, first := newTestInstanceGroupWith(t, windowsTestGroup, func(g *InstanceGroup) {
		g.BeforeReadyScript = windowsMarkerScript
		g.BeforeDeleteScript = windowsVerifyScript
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	first.Increase(1)
	waitForPhase(t, ctx, first, PhaseRunning, 1)

	firstRec := first.(*vcdInstanceGroup)
	close(firstRec.stopCh)
	<-firstRec.doneCh
	firstRec.shutdownOnce.Do(func() {})

	store := newDesiredStateStore(raw.log, raw.InstanceGroupName)
	raw.store = store
	second := newVCDInstanceGroup(raw.log, store, raw, ReconcilerConfig{CreateTimeout: raw.createTimeout})
	second.Start()
	t.Cleanup(func() { _ = second.Shutdown(context.Background()) })

	for hookRuns(t, raw, hookBeforeDelete, "ok")+hookRuns(t, raw, hookBeforeDelete, "failed")+hookRuns(t, raw, hookBeforeDelete, "skipped") < 1 {
		select {
		case <-ctx.Done():
			t.Fatal("before_delete never ran on the leftover")
		case <-time.After(10 * time.Second):
		}
	}
	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeDelete, "ok"), "the leftover's address was looked up and the script ran on it")
	waitForNonDeletedCount(t, ctx, second, 0)
}
