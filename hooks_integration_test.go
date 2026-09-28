package vcd

import (
	"context"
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
