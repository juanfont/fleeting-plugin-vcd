package vcd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerScript records the hook and vApp name on the VM, so later steps can
// prove they run on the same VM with the right variables.
const markerScript = `echo "$FLEETING_HOOK $FLEETING_VAPP_NAME" > /root/fleeting-before-ready`

func hookRuns(t *testing.T, raw *InstanceGroup, hook, result string) float64 {
	t.Helper()
	return counterValue(t, "fleeting_vcd_hook_runs_total",
		map[string]string{"instance_group": raw.InstanceGroupName, "hook": hook, "result": result})
}

// TestInstanceGroup_BeforeReadyHook verifies the before_ready script runs on
// the VM, with the FLEETING_* variables, before it is reported running.
func TestInstanceGroup_BeforeReadyHook(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, ig := newTestInstanceGroup(t)
	raw.BeforeReadyScript = markerScript
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)
	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeReady, "ok"))

	out, err := raw.runRemoteScript(ctx, running[0].IPAddress, "cat /root/fleeting-before-ready", nil)
	require.NoError(t, err)
	assert.Equal(t, "before_ready "+running[0].Name+"\n", out)

	ig.Decrease([]string{running[0].ID})
	waitForNonDeletedCount(t, ctx, ig, 0)
}

// TestInstanceGroup_BeforeReadyFailure verifies a failing before_ready script
// keeps the VM from ever being offered, and leaves nothing behind in vCD.
func TestInstanceGroup_BeforeReadyFailure(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, ig := newTestInstanceGroup(t)
	raw.BeforeReadyScript = "echo refusing; exit 7"
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	for hookRuns(t, raw, hookBeforeReady, "failed") < 1 {
		for _, inst := range ig.Instances() {
			require.NotEqual(t, PhaseRunning, inst.Phase, "a VM whose before_ready script failed must never be offered")
		}
		select {
		case <-ctx.Done():
			t.Fatal("before_ready script never ran")
		case <-time.After(5 * time.Second):
		}
	}

	require.NoError(t, ig.Shutdown(ctx))
	time.Sleep(30 * time.Second) // let vCD settle, as in ShutdownMidCreate
	vApps, _, err := raw.getInstancesInInstanceGroup(context.Background())
	require.NoError(t, err)
	assert.Empty(t, vApps, "the failed VM must be cleaned up")
}

// verifyScript succeeds only on the VM the marker script ran on, and only when
// run as the before_delete hook: a hook "ok" therefore proves where and how it ran.
const verifyScript = `set -e
test "$FLEETING_HOOK" = before_delete
grep -qx "before_ready $FLEETING_VAPP_NAME" /root/fleeting-before-ready`

// TestInstanceGroup_BeforeDeleteHook verifies the before_delete script runs on
// the right VM, with the FLEETING_* variables, when the VM is scaled down.
func TestInstanceGroup_BeforeDeleteHook(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, ig := newTestInstanceGroup(t)
	raw.BeforeReadyScript = markerScript
	raw.BeforeDeleteScript = verifyScript
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)
	ig.Decrease([]string{running[0].ID})
	waitForNonDeletedCount(t, ctx, ig, 0)

	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeDelete, "ok"))
	assert.Zero(t, hookRuns(t, raw, hookBeforeDelete, "failed"))
}

// TestInstanceGroup_BeforeDeleteOnLeftovers simulates a restart: a VM created
// by one reconciler is found as a leftover by the next, which must look up its
// address in vCD and run before_delete on it before deleting it.
func TestInstanceGroup_BeforeDeleteOnLeftovers(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, first := newTestInstanceGroup(t)
	raw.BeforeReadyScript = markerScript
	raw.BeforeDeleteScript = verifyScript
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	first.Increase(1)
	waitForPhase(t, ctx, first, PhaseRunning, 1)

	// Stop the first process's loop without deleting its VM, as a crash would.
	firstRec := first.(*vcdInstanceGroup)
	close(firstRec.stopCh)
	<-firstRec.doneCh
	firstRec.shutdownOnce.Do(func() {}) // its cleanup Shutdown must not delete the VM

	store := newDesiredStateStore(raw.log, raw.InstanceGroupName)
	raw.store = store
	second := newVCDInstanceGroup(raw.log, store, raw, ReconcilerConfig{})
	second.Start()
	t.Cleanup(func() { _ = second.Shutdown(context.Background()) })

	for hookRuns(t, raw, hookBeforeDelete, "ok")+hookRuns(t, raw, hookBeforeDelete, "failed")+hookRuns(t, raw, hookBeforeDelete, "skipped") < 1 {
		select {
		case <-ctx.Done():
			t.Fatal("before_delete never ran on the leftover")
		case <-time.After(5 * time.Second):
		}
	}
	assert.Equal(t, 1.0, hookRuns(t, raw, hookBeforeDelete, "ok"), "the leftover's address was looked up and the script ran on it")
	waitForNonDeletedCount(t, ctx, second, 0)
}

// TestInstanceGroup_NestedVirtualization verifies nested_virtualization gives
// the guest a CPU with hardware virtualization.
func TestInstanceGroup_NestedVirtualization(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, ig := newTestInstanceGroup(t)
	raw.NestedVirtualization = true
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)

	out, err := raw.runRemoteScript(ctx, running[0].IPAddress, "grep -cE 'vmx|svm' /proc/cpuinfo || true", nil)
	require.NoError(t, err)
	assert.NotEqual(t, "0", strings.TrimSpace(out), "the guest CPU must expose vmx or svm")

	ig.Decrease([]string{running[0].ID})
	waitForNonDeletedCount(t, ctx, ig, 0)
}

// TestInstanceGroup_AppliesVMSize verifies the guest gets the group's CPU,
// memory and disk size. Set VCD_SIZING_POLICY to test a sizing policy.
func TestInstanceGroup_AppliesVMSize(t *testing.T) {
	skipIfNoVCDEnv(t)

	raw, ig := newTestInstanceGroup(t)
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	running := waitForPhase(t, ctx, ig, PhaseRunning, 1)

	out, err := raw.runRemoteScript(ctx, running[0].IPAddress,
		`nproc; awk '/^MemTotal/ {print int($2/1024)}' /proc/meminfo; lsblk -bdn -o SIZE,TYPE | awk '$2=="disk" {print $1}' | sort -n | tail -1`, nil)
	require.NoError(t, err)
	var cpus int
	var memoryMB, diskBytes int64
	_, err = fmt.Sscan(out, &cpus, &memoryMB, &diskBytes)
	require.NoError(t, err, "output: %q", out)
	targets, err := raw.getCreateTargets(ctx)
	require.NoError(t, err)
	want := targets.size
	assert.Equal(t, want.cpus, cpus)
	assert.LessOrEqual(t, memoryMB, want.memoryMB)
	assert.GreaterOrEqual(t, memoryMB, want.memoryMB*85/100, "the kernel keeps some memory for itself")
	assert.GreaterOrEqual(t, diskBytes, int64(raw.DiskSizeGB)<<30)

	ig.Decrease([]string{running[0].ID})
	waitForNonDeletedCount(t, ctx, ig, 0)
}
