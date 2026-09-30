package vcd

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaitForSSHReadiness_HonoursContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close()) // nothing listens: every dial is refused

	g := &InstanceGroup{log: testLogger()}
	g.settings.Password = "unused"
	g.settings.ProtocolPort = port

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = g.waitForSSHReadiness(ctx, "127.0.0.1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestSleepContext(t *testing.T) {
	require.NoError(t, sleepContext(context.Background(), time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

func TestWaitForStable_RestartsCountOnFailure(t *testing.T) {
	results := []bool{true, true, false, true, true, true, true}
	calls := 0
	var drops []int
	err := waitForStable(context.Background(), 3, 10, time.Millisecond, func(context.Context) bool {
		r := results[calls]
		calls++
		return r
	}, func(streak int) { drops = append(drops, streak) })
	require.NoError(t, err)
	assert.Equal(t, 6, calls, "two successes, a drop, then three in a row")
	assert.Equal(t, []int{2}, drops, "one drop, reported with the streak it ended")
}

func TestWaitForStable_GivesUpAfterMaxChecks(t *testing.T) {
	calls := 0
	err := waitForStable(context.Background(), 3, 5, time.Millisecond, func(context.Context) bool {
		calls++
		return calls%2 == 0 // never three in a row
	}, nil)
	require.ErrorContains(t, err, "not stable")
	assert.Equal(t, 5, calls)
}

func TestWaitForStable_HonoursContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := waitForStable(ctx, 3, 1000, 10*time.Millisecond, func(context.Context) bool { return false }, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWindowsStability_SkippedOnLinux(t *testing.T) {
	g := &InstanceGroup{log: testLogger()}
	g.settings.ProtocolPort = 1 // nothing listens: a real check could never pass
	start := time.Now()
	require.NoError(t, g.waitForWindowsStability(context.Background(), "127.0.0.1"))
	assert.Less(t, time.Since(start), 100*time.Millisecond)
}

func TestWindowsStability_WaitsForConsecutiveOpenPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	restore := setWindowsStability(4, 50, 10*time.Millisecond)
	defer restore()
	g := &InstanceGroup{log: testLogger()}
	g.settings.OS = "windows"
	g.settings.ProtocolPort = l.Addr().(*net.TCPAddr).Port
	start := time.Now()
	require.NoError(t, g.waitForWindowsStability(context.Background(), "127.0.0.1"))
	assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond, "four checks, 10ms apart")
}

// setWindowsStability shrinks the stability rule for tests.
func setWindowsStability(required, max int, interval time.Duration) func() {
	r, m, i := windowsStableChecks, windowsStableMaxChecks, windowsStableInterval
	windowsStableChecks, windowsStableMaxChecks, windowsStableInterval = required, max, interval
	return func() { windowsStableChecks, windowsStableMaxChecks, windowsStableInterval = r, m, i }
}

func TestWaitForStable_FailuresBeforeFirstSuccessAreNotDrops(t *testing.T) {
	results := []bool{false, false, true, true}
	calls := 0
	var drops []int
	require.NoError(t, waitForStable(context.Background(), 2, 10, time.Millisecond, func(context.Context) bool {
		r := results[calls]
		calls++
		return r
	}, func(streak int) { drops = append(drops, streak) }))
	assert.Empty(t, drops, "a port that is not up yet has not dropped")
}
