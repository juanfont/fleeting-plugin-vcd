package vcd

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/go-vcloud-director/v3/govcd"
)

var errVCDRefuses = errors.New("error deleting vApp: API Error: 400: Unable to perform this action")

// reconcileUntilFailed runs cycles, skipping the retry delays, until the delete
// of the vApp has failed the given number of times in total.
func reconcileUntilFailed(t *testing.T, r *vcdInstanceGroup, href string, failures int) {
	t.Helper()
	require.Eventually(t, func() bool {
		inst, ok := r.store.GetByVAppHREF(href)
		if ok && inst.Phase == PhasePendingDelete && inst.RetryCount >= failures {
			return true
		}
		if ok && inst.Phase == PhasePendingDelete {
			r.store.UpdateInstance(inst.IntentID, func(i *Instance) { i.NextRetryAfter = nil })
		}
		r.reconcileOnce(false)
		return false
	}, 3*time.Second, 5*time.Millisecond)
}

func TestStuckLeftover_ReleasesHoldAfterThreeFailures(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{create: countingCreate(&creates), delete: func(string) error { return errVCDRefuses }}
	stuck := testVApp(1, false)
	ops.setVApps([]*govcd.VApp{stuck})
	r, buf := newLoggedHeldReconciler(t, ops)
	r.store.AddCreateIntent("new")

	reconcileUntilFailed(t, r, stuck.VApp.HREF, 2)
	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	require.Zero(t, creates.Load(), "two failures may still be a passing problem")

	reconcileUntilFailed(t, r, stuck.VApp.HREF, 3)
	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return creates.Load() == 1 }, time.Second, 5*time.Millisecond)

	reconcileUntilFailed(t, r, stuck.VApp.HREF, 5)
	assert.Equal(t, 1, strings.Count(buf.String(), "keeps failing to delete"), "warned once, not on every retry")
	assert.Contains(t, buf.String(), "leftovers_stuck=1")
}

func TestStuckLeftover_OthersStillHoldCreates(t *testing.T) {
	var creates atomic.Int32
	stuck, slow := testVApp(1, false), testVApp(2, false)
	release := make(chan struct{})
	ops := &fakeOps{create: countingCreate(&creates), delete: func(href string) error {
		if href == stuck.VApp.HREF {
			return errVCDRefuses
		}
		<-release
		return nil
	}}
	ops.setVApps([]*govcd.VApp{stuck, slow})
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("new")

	reconcileUntilFailed(t, r, stuck.VApp.HREF, 3)
	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, creates.Load(), "a slow delete is not a stuck one")

	close(release)
	require.Eventually(t, func() bool { r.reconcileOnce(false); return creates.Load() == 1 }, time.Second, 5*time.Millisecond)
}

func TestStuckLeftover_MetricClearsOnceDeleted(t *testing.T) {
	var refuse atomic.Bool
	refuse.Store(true)
	stuck := testVApp(1, false)
	ops := &fakeOps{delete: func(string) error {
		if refuse.Load() {
			return errVCDRefuses
		}
		return nil
	}}
	ops.setVApps([]*govcd.VApp{stuck})
	r, _ := newLoggedHeldReconciler(t, ops)

	reconcileUntilFailed(t, r, stuck.VApp.HREF, 3)
	r.reconcileOnce(false)
	assert.Equal(t, 1.0, gaugeValue(t, "fleeting_vcd_stuck_deletes", t.Name()))
	assert.Equal(t, 1, r.DebugStatus().StuckDeletes)

	refuse.Store(false)
	r.store.UpdateInstance(stuck.VApp.HREF, func(i *Instance) { i.NextRetryAfter = nil })
	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return r.store.LeftoverCount() == 0 }, time.Second, 5*time.Millisecond)
	r.reconcileOnce(false)
	assert.Zero(t, gaugeValue(t, "fleeting_vcd_stuck_deletes", t.Name()))
	assert.Zero(t, r.DebugStatus().StuckDeletes)
}

// Retries of a failed create must not make the later delete look stuck.
func TestStuckDelete_IgnoresCreateRetries(t *testing.T) {
	assert.False(t, Instance{Phase: PhasePendingDelete, RetryCount: 5}.DeleteStuck())
	assert.True(t, Instance{Phase: PhaseDeleting, DeleteFailures: 3}.DeleteStuck())
	assert.False(t, Instance{Phase: PhaseDeleted, DeleteFailures: 3}.DeleteStuck())
}

func TestDebug_ShowsStuckDeletes(t *testing.T) {
	srv, store := newTestDebugServer(t, DebugStatus{StuckDeletes: 1})
	store.AddLeftover("https://vcd/vapp-old", "runner-old")
	store.AddLeftover("https://vcd/vapp-new", "runner-new")
	store.UpdateInstance("https://vcd/vapp-old", func(i *Instance) { i.DeleteFailures = 3 })

	_, body, _ := get(t, srv.URL+"/fragments/summary")
	assert.Contains(t, body, "1 stuck")
	_, body, _ = get(t, srv.URL+"/fragments/instances")
	assert.Equal(t, 1, strings.Count(body, "delete stuck"))

	_, body, _ = get(t, srv.URL+"/api/status")
	var out struct {
		Status    map[string]any `json:"status"`
		Instances []struct {
			Name        string `json:"name"`
			DeleteStuck bool   `json:"delete_stuck"`
		} `json:"instances"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	assert.EqualValues(t, 1, out.Status["stuck_deletes"])
	for _, i := range out.Instances {
		assert.Equal(t, i.Name == "runner-old", i.DeleteStuck, i.Name)
	}
}
