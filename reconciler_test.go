package vcd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/go-vcloud-director/v3/govcd"
	"github.com/vmware/go-vcloud-director/v3/types/v56"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

type fakeOps struct {
	mu      sync.Mutex
	vApps   []*govcd.VApp
	polled  []string
	deleted []string
	create  func(context.Context) (*createResult, error)
	delete  func(href string) error
	owned   map[string]bool

	listErr      error
	pollVMBlocks bool
	unread       []string
	events       []string

	beforeDeleteFn func(ctx context.Context)
}

func (f *fakeOps) getInstancesInInstanceGroup(ctx context.Context) ([]*govcd.VApp, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, nil, f.listErr
	}
	return append([]*govcd.VApp(nil), f.vApps...), append([]string(nil), f.unread...), nil
}

func (f *fakeOps) setListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

func (f *fakeOps) setVApps(vApps []*govcd.VApp) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vApps = vApps
}

func (f *fakeOps) pollVM(ctx context.Context, vmHREF string) (*vmPollResult, error) {
	f.mu.Lock()
	f.polled = append(f.polled, vmHREF)
	blocks := f.pollVMBlocks
	f.mu.Unlock()
	if blocks {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &vmPollResult{IP: "10.0.0.1", OSType: "debian12_64Guest"}, nil
}

func (f *fakeOps) polledCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.polled)
}

func (f *fakeOps) createInstance(ctx context.Context) (*createResult, error) {
	if f.create != nil {
		return f.create(ctx)
	}
	return nil, errors.New("unexpected create")
}

func (f *fakeOps) deleteInstance(href string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, href)
	f.events = append(f.events, "delete:"+href)
	f.mu.Unlock()
	if f.delete != nil {
		return f.delete(href)
	}
	return nil
}

func (f *fakeOps) cleanUpInstanceByName(name string) error {
	return f.deleteInstance("name:" + name)
}

func (f *fakeOps) ownsVApp(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owned[name]
}

func (f *fakeOps) createRecorded(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.owned, name)
}

func newFakeReconciler(t *testing.T, ops *fakeOps, config ReconcilerConfig) *vcdInstanceGroup {
	t.Helper()
	log := testLogger()
	r := newVCDInstanceGroup(log, newDesiredStateStore(log, t.Name()), nil, config)
	r.ops = ops
	r.endStartupHold()
	return r
}

// testVApp builds a discovered vApp named runner-<i>, with one VM unless empty.
func testVApp(i int, empty bool) *govcd.VApp {
	vapp := &govcd.VApp{VApp: &types.VApp{
		HREF:   fmt.Sprintf("https://vcd/vapp-%d", i),
		Name:   fmt.Sprintf("runner-%d", i),
		Status: 4,
	}}
	if !empty {
		vapp.VApp.Children = &types.VAppChildren{VM: []*types.Vm{{
			HREF: fmt.Sprintf("https://vcd/vm-%d", i), Name: fmt.Sprintf("vm-%d", i), Status: 4,
		}}}
	}
	return vapp
}

// blocker counts concurrent calls and holds them until released.
type blocker struct {
	inFlight, peak atomic.Int32
	release        chan struct{}
}

func newBlocker() *blocker { return &blocker{release: make(chan struct{})} }

func (b *blocker) enter() {
	n := b.inFlight.Add(1)
	for {
		p := b.peak.Load()
		if n <= p || b.peak.CompareAndSwap(p, n) {
			break
		}
	}
	<-b.release
	b.inFlight.Add(-1)
}

func queueDeletes(r *vcdInstanceGroup, n int) {
	for i := 0; i < n; i++ {
		href := fmt.Sprintf("https://vcd/old-%d", i)
		r.store.AddPreexisting(href, fmt.Sprintf("old-%d", i), "", "", "", "", "")
		r.store.MarkForDeletion(href)
	}
}

func TestReconciler_CreatesAndDeletesShareOperationLimit(t *testing.T) {
	b := newBlocker()
	ops := &fakeOps{
		create: func(context.Context) (*createResult, error) { b.enter(); return nil, errors.New("boom") },
		delete: func(string) error { b.enter(); return nil },
	}
	r := newFakeReconciler(t, ops, ReconcilerConfig{MaxConcurrentOperations: 4, MaxConcurrentCreates: 3, MaxConcurrentDeletes: 5})
	queueDeletes(r, 5)
	for i := 0; i < 5; i++ {
		r.store.AddCreateIntent(fmt.Sprintf("new-%d", i))
	}

	r.dispatchCreates()
	r.dispatchDeletes()
	require.Eventually(t, func() bool { return b.inFlight.Load() == 4 }, time.Second, 5*time.Millisecond)
	r.dispatchCreates()
	r.dispatchDeletes()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, int32(4), b.peak.Load())

	close(b.release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, r.limiter.drain(ctx))
}

func TestReconciler_DeleteBacklogLeavesSlotForCreates(t *testing.T) {
	b := newBlocker()
	created := make(chan struct{}, 1)
	ops := &fakeOps{
		create: func(context.Context) (*createResult, error) { created <- struct{}{}; return nil, errors.New("boom") },
		delete: func(string) error { b.enter(); return nil },
	}
	r := newFakeReconciler(t, ops, ReconcilerConfig{MaxConcurrentOperations: 4})
	queueDeletes(r, 10)
	r.dispatchDeletes()
	require.Eventually(t, func() bool { return b.inFlight.Load() == 3 }, time.Second, 5*time.Millisecond)

	r.store.AddCreateIntent("new")
	r.dispatchCreates()
	select {
	case <-created:
	case <-time.After(time.Second):
		t.Fatal("create did not start while deletes held their share")
	}
	close(b.release)
}

func TestReconciler_ThrottlePausePausesDispatch(t *testing.T) {
	ops := &fakeOps{
		create: func(context.Context) (*createResult, error) {
			t.Error("create dispatched during pause")
			return nil, errors.New("x")
		},
		delete: func(string) error { t.Error("delete dispatched during pause"); return nil },
	}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	r.throttle.throttled("test")
	r.store.AddCreateIntent("a")
	queueDeletes(r, 1)

	r.dispatchCreates()
	r.dispatchDeletes()

	inst, _ := r.store.GetByIntentID("a")
	assert.Equal(t, PhasePendingCreate, inst.Phase)
	assert.Len(t, r.store.GetPendingDeletes(), 1)
}

func TestReconciler_CompletedOperationResetsThrottleBackoff(t *testing.T) {
	ops := &fakeOps{create: func(context.Context) (*createResult, error) {
		return &createResult{VAppHREF: "https://vcd/vapp-1", VAppName: "runner-1"}, nil
	}}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	r.throttle.bo = testGate(time.Minute).bo
	now := time.Now()
	r.throttle.now = func() time.Time { return now }
	r.throttle.throttled("a")
	now = now.Add(time.Minute)
	r.throttle.throttled("b") // escalated to 2m
	now = now.Add(2 * time.Minute)

	r.store.AddCreateIntent("a")
	r.doCreate("a")

	r.throttle.throttled("c")
	assert.Equal(t, now.Add(time.Minute), r.throttle.pausedUntil)
}

func TestReconciler_RecordsLastReconcileTime(t *testing.T) {
	r := newFakeReconciler(t, &fakeOps{}, ReconcilerConfig{})
	before := float64(time.Now().Unix())
	r.reconcileOnce(false)
	assert.GreaterOrEqual(t, gaugeValue(t, "fleeting_vcd_last_reconcile_timestamp_seconds", t.Name()), before)
}

// gaugeValue reads a gauge for one instance group from the default registry.
func gaugeValue(t *testing.T, name, group string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == instanceGroupLabel && label.GetValue() == group {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	t.Fatalf("gauge %s{%s=%q} not found", name, instanceGroupLabel, group)
	return 0
}

func TestConfig_MaxConcurrentOperationsDefault(t *testing.T) {
	g := &InstanceGroup{}
	require.NoError(t, g.populate())
	assert.Equal(t, defaultMaxConcurrentOperations, g.MaxConcurrentOperations)
}

func TestPoll_QueuesLeftoversThroughLimiter(t *testing.T) {
	b := newBlocker()
	ops := &fakeOps{delete: func(string) error { b.enter(); return nil }}
	var vApps []*govcd.VApp
	for i := 0; i < 50; i++ {
		vApps = append(vApps, testVApp(i, i%10 == 0))
	}
	ops.setVApps(vApps)
	r := newFakeReconciler(t, ops, ReconcilerConfig{MaxConcurrentOperations: 4})

	r.pollVCD()
	assert.Zero(t, ops.polledCount(), "leftovers must not cost a VM read")
	assert.Len(t, r.store.GetPendingDeletes(), 50)
	assert.Zero(t, b.inFlight.Load(), "polling must not start deletes")

	r.dispatchDeletes()
	require.Eventually(t, func() bool { return b.inFlight.Load() == 3 }, time.Second, 5*time.Millisecond)
	r.pollVCD()
	r.dispatchDeletes()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, int32(3), b.peak.Load())
	close(b.release)
}

func TestPoll_DoesNotQueueVAppOfCreateInFlight(t *testing.T) {
	ops := &fakeOps{owned: map[string]bool{"runner-1": true, "runner-2": true}}
	ops.setVApps([]*govcd.VApp{testVApp(1, true), testVApp(2, false)})
	r := newFakeReconciler(t, ops, ReconcilerConfig{})

	r.pollVCD()
	assert.Empty(t, r.store.GetAll())
}

func TestCreate_RecordsHREFBeforeReleasingOwnership(t *testing.T) {
	ops := &fakeOps{owned: map[string]bool{"runner-1": true}}
	ops.create = func(context.Context) (*createResult, error) {
		return &createResult{VAppHREF: "https://vcd/vapp-1", VAppName: "runner-1", VMName: "vm-1"}, nil
	}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("intent")

	r.doCreate("intent")
	assert.False(t, ops.ownsVApp("runner-1"))

	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r.pollVCD()
	inst, ok := r.store.GetByVAppHREF("https://vcd/vapp-1")
	require.True(t, ok)
	assert.Equal(t, "intent", inst.IntentID)
	assert.False(t, inst.Leftover)
	assert.Len(t, r.store.GetAll(), 1)
}

func TestPoll_LeftoverRemovedElsewhereIsMarkedDeleted(t *testing.T) {
	ops := &fakeOps{}
	ops.setVApps([]*govcd.VApp{testVApp(1, false), testVApp(2, false)})
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	r.pollVCD()

	ops.setVApps([]*govcd.VApp{testVApp(2, false)})
	for i := 0; i < missedPollsBeforeDisappeared; i++ {
		r.pollVCD()
	}
	inst, _ := r.store.GetByVAppHREF("https://vcd/vapp-1")
	assert.Equal(t, PhaseDeleted, inst.Phase)
}

func TestUpdate_HidesLeftovers(t *testing.T) {
	ops := &fakeOps{}
	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	g := &InstanceGroup{log: testLogger(), InstanceGroupName: t.Name(), ig: r}
	r.pollVCD()

	var reported []string
	require.NoError(t, g.Update(context.Background(), func(id string, _ provider.State) {
		reported = append(reported, id)
	}))
	assert.Empty(t, reported)
}

func TestInstanceGroup_OwnsVApp(t *testing.T) {
	g := &InstanceGroup{}
	assert.False(t, g.ownsVApp("runner-1"))

	g.inflightCreates.Store("runner-1", struct{}{})
	assert.True(t, g.ownsVApp("runner-1"))
	g.createRecorded("runner-1")
	assert.False(t, g.ownsVApp("runner-1"))

	g.failedCreateCleanups.Store("runner-2", time.Now())
	assert.True(t, g.ownsVApp("runner-2"))
}

func TestShutdown_ReturnsWhenContextEndsDuringDelete(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	ops := &fakeOps{delete: func(string) error { <-block; return nil }}
	r := newShutdownReconciler(t, ops)
	r.store.AddLeftover("https://vcd/vapp-1", "runner-1")
	r.Start()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Shutdown(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after its context ended")
	}
}

// trackRunning stores a Running instance for testVApp(i, ...).
func trackRunning(r *vcdInstanceGroup, i int) {
	intent := fmt.Sprintf("intent-%d", i)
	r.store.AddCreateIntent(intent)
	r.store.UpdateInstance(intent, func(inst *Instance) {
		inst.Phase = PhaseRunning
		inst.ID = fmt.Sprintf("https://vcd/vapp-%d", i)
		inst.Name = fmt.Sprintf("runner-%d", i)
	})
}

func TestPoll_SlowVMReadDoesNotBlockDispatch(t *testing.T) {
	ops := &fakeOps{pollVMBlocks: true}
	r := newFakeReconciler(t, ops, ReconcilerConfig{PollReadTimeout: 20 * time.Millisecond})
	for i := 1; i <= 3; i++ {
		trackRunning(r, i)
	}
	ops.setVApps([]*govcd.VApp{testVApp(1, false), testVApp(2, false), testVApp(3, false)})

	start := time.Now()
	require.NoError(t, r.pollVCD())
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, 1, ops.polledCount(), "VM reads stop for this cycle after the first read fails")
}

func TestPoll_ListFailureIsReportedAndKeepsState(t *testing.T) {
	ops := &fakeOps{listErr: errors.New("search failed")}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	trackRunning(r, 1)

	for i := 0; i < missedPollsBeforeDisappeared+1; i++ {
		require.Error(t, r.pollVCD())
	}
	inst, _ := r.store.GetByVAppHREF("https://vcd/vapp-1")
	assert.Equal(t, PhaseRunning, inst.Phase)
	assert.Zero(t, inst.MissedPolls)
}

// newShutdownReconciler returns a reconciler with an InstanceGroup, which Shutdown needs.
func newShutdownReconciler(t *testing.T, ops *fakeOps) *vcdInstanceGroup {
	t.Helper()
	log := testLogger()
	g := &InstanceGroup{log: log, InstanceGroupName: t.Name(), VAppNamePrefix: "runner-"}
	r := newVCDInstanceGroup(log, newDesiredStateStore(log, t.Name()), g, ReconcilerConfig{})
	r.ops = ops
	r.endStartupHold()
	return r
}

func TestCreate_DeadlineReleasesSlot(t *testing.T) {
	ops := &fakeOps{create: func(ctx context.Context) (*createResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	r := newFakeReconciler(t, ops, ReconcilerConfig{CreateTimeout: 30 * time.Millisecond})
	r.store.AddCreateIntent("slow")
	r.dispatchCreates()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, r.limiter.drain(ctx))
	inst, _ := r.store.GetByIntentID("slow")
	assert.Equal(t, PhasePendingCreate, inst.Phase)
	assert.Contains(t, inst.LastError, "deadline exceeded")
}

func TestCreate_ShutdownCancelsInFlightCreate(t *testing.T) {
	started := make(chan struct{})
	ops := &fakeOps{create: func(ctx context.Context) (*createResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	r := newShutdownReconciler(t, ops)
	r.Start() // Shutdown waits for the loop to exit
	r.store.AddCreateIntent("slow")
	r.dispatchCreates()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, r.Shutdown(ctx))
	assert.Less(t, time.Since(start), time.Second)
}

func TestConfig_CreateTimeout(t *testing.T) {
	g := &InstanceGroup{}
	require.NoError(t, g.populate())
	assert.Equal(t, defaultCreateTimeout, g.createTimeout)
	for _, bad := range []string{"0s", "-1m", "soon"} {
		require.Error(t, (&InstanceGroup{CreateTimeout: bad}).populate(), bad)
	}
}

// newHeldReconciler returns a reconciler as it is right after a start.
func newHeldReconciler(t *testing.T, ops *fakeOps, config ReconcilerConfig) *vcdInstanceGroup {
	t.Helper()
	log := testLogger()
	r := newVCDInstanceGroup(log, newDesiredStateStore(log, t.Name()), nil, config)
	r.ops = ops
	return r
}

func countingCreate(n *atomic.Int32) func(context.Context) (*createResult, error) {
	return func(context.Context) (*createResult, error) {
		n.Add(1)
		return nil, errors.New("stop here")
	}
}

func TestStartup_HoldsCreatesUntilLeftoversDeleted(t *testing.T) {
	var creates atomic.Int32
	release := make(chan struct{})
	ops := &fakeOps{create: countingCreate(&creates), delete: func(string) error { <-release; return nil }}
	ops.setVApps([]*govcd.VApp{testVApp(1, false), testVApp(2, false)})
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("new")

	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, creates.Load(), "creates must wait for startup cleanup")

	close(release)
	require.Eventually(t, func() bool { return r.store.LeftoverCount() == 0 }, time.Second, 5*time.Millisecond)
	ops.setVApps(nil)
	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return creates.Load() == 1 }, time.Second, 5*time.Millisecond)
}

func TestStartup_KeepsCreateSlotDuringHold(t *testing.T) {
	b := newBlocker()
	ops := &fakeOps{delete: func(string) error { b.enter(); return nil }}
	var vApps []*govcd.VApp
	for i := 0; i < 10; i++ {
		vApps = append(vApps, testVApp(i, false))
	}
	ops.setVApps(vApps)
	r := newHeldReconciler(t, ops, ReconcilerConfig{MaxConcurrentOperations: 4})

	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return b.inFlight.Load() == 3 }, time.Second, 5*time.Millisecond)
	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, int32(3), b.peak.Load(), "stuck leftover deletes must not take the slot creates need once the hold ends")
	close(b.release)
}

func TestStartup_NoLeftoversEndsHoldAtOnce(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{create: countingCreate(&creates)}
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("new")

	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return creates.Load() == 1 }, time.Second, 5*time.Millisecond)
}

func TestStartup_FailedFirstPollKeepsHold(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{listErr: errors.New("vCD unreachable"), create: countingCreate(&creates)}
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("new")

	r.reconcileOnce(false)
	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, creates.Load())
	assert.True(t, r.startupHold)
}

func TestStartup_TimeoutReleasesHold(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{create: countingCreate(&creates), delete: func(string) error { return errors.New("vApp has 2 VMs") }}
	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r := newHeldReconciler(t, ops, ReconcilerConfig{StartupCleanupTimeout: time.Hour})
	r.store.AddCreateIntent("new")

	r.reconcileOnce(false)
	assert.True(t, r.startupHold)

	r.startedAt = time.Now().Add(-2 * time.Hour)
	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return creates.Load() == 1 }, time.Second, 5*time.Millisecond)
}

func TestStartup_LaterLeftoversDoNotHoldCreates(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{create: countingCreate(&creates), delete: func(string) error { select {} }}
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.reconcileOnce(false) // empty group: hold ends

	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r.store.AddCreateIntent("new")
	r.reconcileOnce(false)
	require.Eventually(t, func() bool { return creates.Load() == 1 }, time.Second, 5*time.Millisecond)
}

func TestConfig_StartupCleanupTimeout(t *testing.T) {
	g := &InstanceGroup{}
	require.NoError(t, g.populate())
	assert.Equal(t, defaultStartupCleanupTimeout, g.startupCleanupTimeout)
	for _, bad := range []string{"0s", "-1m", "later"} {
		require.Error(t, (&InstanceGroup{StartupCleanupTimeout: bad}).populate(), bad)
	}
}

func TestPoll_UnreadVAppIsNotMarkedMissing(t *testing.T) {
	ops := &fakeOps{unread: []string{"https://vcd/vapp-1"}}
	ops.setVApps([]*govcd.VApp{testVApp(2, false)})
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	trackRunning(r, 1)
	trackRunning(r, 2)

	for i := 0; i < missedPollsBeforeDisappeared+1; i++ {
		require.ErrorIs(t, r.pollVCD(), errIncompletePoll)
	}
	inst, _ := r.store.GetByVAppHREF("https://vcd/vapp-1")
	assert.Equal(t, PhaseRunning, inst.Phase, "a vApp vCD listed but we could not read is not gone")
	assert.Zero(t, inst.MissedPolls)
}

func TestPoll_FailedVMReadKeepsLastIP(t *testing.T) {
	ops := &fakeOps{pollVMBlocks: true}
	r := newFakeReconciler(t, ops, ReconcilerConfig{PollReadTimeout: 20 * time.Millisecond})
	trackRunning(r, 1)
	r.store.UpdateInstance("intent-1", func(inst *Instance) { inst.IPAddress = "10.0.0.9" })
	ops.setVApps([]*govcd.VApp{testVApp(1, false)})

	require.NoError(t, r.pollVCD())
	inst, _ := r.store.GetByIntentID("intent-1")
	assert.Equal(t, "10.0.0.9", inst.IPAddress)
}

func TestStartup_IncompleteFirstPollKeepsHold(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{create: countingCreate(&creates), unread: []string{"https://vcd/vapp-1"}}
	r := newHeldReconciler(t, ops, ReconcilerConfig{})
	r.store.AddCreateIntent("new")

	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, creates.Load(), "an unread vApp may be a leftover")
	assert.True(t, r.startupHold)
}

func TestStartup_TimeoutWaitsForFirstSuccessfulPoll(t *testing.T) {
	var creates atomic.Int32
	ops := &fakeOps{listErr: errors.New("vCD unreachable"), create: countingCreate(&creates), delete: func(string) error { select {} }}
	r := newHeldReconciler(t, ops, ReconcilerConfig{StartupCleanupTimeout: time.Hour})
	r.store.AddCreateIntent("new")
	r.startedAt = time.Now().Add(-2 * time.Hour) // unreachable for longer than the timeout

	r.reconcileOnce(false)
	assert.True(t, r.startupHold)

	ops.setListErr(nil)
	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r.reconcileOnce(false)
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, creates.Load(), "the first successful poll found leftovers; they are deleted before creating")
	assert.True(t, r.startupHold)
}

func (f *fakeOps) beforeDelete(ctx context.Context, inst Instance) {
	f.mu.Lock()
	f.events = append(f.events, "hook:"+inst.ID)
	fn := f.beforeDeleteFn
	f.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

func (f *fakeOps) eventLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func TestBeforeDelete_RunsOnceAcrossDeleteRetries(t *testing.T) {
	calls := 0
	ops := &fakeOps{delete: func(string) error {
		calls++
		if calls == 1 {
			return errors.New("vCD busy")
		}
		return nil
	}}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	trackRunning(r, 1)
	r.store.MarkForDeletion("https://vcd/vapp-1")

	r.doDelete("intent-1", "https://vcd/vapp-1")
	r.doDelete("intent-1", "https://vcd/vapp-1")
	assert.Equal(t, []string{"hook:https://vcd/vapp-1", "delete:https://vcd/vapp-1", "delete:https://vcd/vapp-1"}, ops.eventLog())
}

func TestBeforeDelete_RunsForLeftovers(t *testing.T) {
	ops := &fakeOps{}
	ops.setVApps([]*govcd.VApp{testVApp(1, false)})
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	require.NoError(t, r.pollVCD())
	r.dispatchDeletes()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, r.limiter.drain(ctx))
	assert.Equal(t, []string{"hook:https://vcd/vapp-1", "delete:https://vcd/vapp-1"}, ops.eventLog())
}

func TestBeforeDelete_NotForFailedCreateCleanups(t *testing.T) {
	ops := &fakeOps{}
	r := newShutdownReconciler(t, ops)
	r.ig.failedCreateCleanups.Store("runner-9", time.Now())
	r.dispatchCreateCleanups()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, r.limiter.drain(ctx))
	assert.Equal(t, []string{"delete:name:runner-9"}, ops.eventLog())
}

func TestBeforeDelete_RunsAtShutdown(t *testing.T) {
	ops := &fakeOps{}
	r := newShutdownReconciler(t, ops)
	trackRunning(r, 1)
	r.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, r.Shutdown(ctx))
	assert.Equal(t, []string{"hook:https://vcd/vapp-1", "delete:https://vcd/vapp-1"}, ops.eventLog())
}

func TestBeforeDelete_SurvivesShutdownCancel(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var hookCtxErr error
	ops := &fakeOps{}
	r := newFakeReconciler(t, ops, ReconcilerConfig{})
	ops.beforeDeleteFn = func(ctx context.Context) {
		close(started)
		<-release
		hookCtxErr = ctx.Err()
	}
	trackRunning(r, 1)
	r.store.MarkForDeletion("https://vcd/vapp-1")

	done := make(chan struct{})
	go func() { r.doDelete("intent-1", "https://vcd/vapp-1"); close(done) }()
	<-started
	r.cancel() // Shutdown ends in-flight creates, not the drain of a VM being deleted
	close(release)
	<-done
	assert.NoError(t, hookCtxErr)
}

func TestShutdown_RunsBeforeDeleteHooksInParallel(t *testing.T) {
	var inFlight, peak atomic.Int32
	ops := &fakeOps{}
	ops.beforeDeleteFn = func(context.Context) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
		inFlight.Add(-1)
	}
	r := newShutdownReconciler(t, ops)
	for i := 1; i <= 4; i++ {
		trackRunning(r, i)
	}
	r.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, r.Shutdown(ctx))
	assert.Greater(t, peak.Load(), int32(1), "hooks for different VMs run at the same time")
	assert.Less(t, time.Since(start), 600*time.Millisecond)
	assert.Len(t, ops.deleted, 4)
}
