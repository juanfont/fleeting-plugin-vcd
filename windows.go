package vcd

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Windows guest customization reboots the VM, and SSH can answer (and accept a
// login) before that reboot has happened. A job handed out then would be killed
// by the reboot. So a Windows VM is only considered reachable once its SSH port
// has answered windowsStableChecks consecutive checks: 15 checks 20s apart,
// restarting on any drop, giving up after 50 checks. See
// docs/windows-readiness.md for the evidence behind these numbers and why vCD's
// customization status cannot be used instead. Variables so tests can shrink
// them.
var (
	windowsStableChecks    = 15
	windowsStableMaxChecks = 50
	windowsStableInterval  = 20 * time.Second
)

// waitForWindowsStability waits until a Windows VM's SSH port has stayed up
// for the stability window. It does nothing for other operating systems.
func (g *InstanceGroup) waitForWindowsStability(ctx context.Context, ipAddress string) error {
	if !g.isWindows() {
		return nil
	}
	addr := net.JoinHostPort(ipAddress, strconv.Itoa(g.sshPort()))
	g.log.Info("waiting for Windows VM to be stable", "addr", addr,
		"checks", windowsStableChecks, "interval", windowsStableInterval)
	start := time.Now()
	err := waitForStable(ctx, windowsStableChecks, windowsStableMaxChecks, windowsStableInterval,
		func(ctx context.Context) bool {
			conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return false
			}
			conn.Close()
			return true
		},
		func(streak int) {
			// A reboot, or a healthy VM missing a single check.
			g.log.Warn("Windows VM SSH port dropped, restarting stability count",
				"addr", addr, "checks_passed", streak, "since_wait_start", time.Since(start).Round(time.Second))
		})
	if err != nil {
		return fmt.Errorf("windows VM %s: %w", addr, err)
	}
	g.log.Info("Windows VM is stable", "addr", addr)
	return nil
}

// waitForStable calls probe every interval until it succeeds required times in
// a row. A failure restarts the count; onDrop (if set) is told how many checks
// had passed when a success streak ends. It gives up after maxChecks probes.
func waitForStable(ctx context.Context, required, maxChecks int, interval time.Duration, probe func(context.Context) bool, onDrop func(streak int)) error {
	consecutive := 0
	for i := 1; i <= maxChecks; i++ {
		if probe(ctx) {
			consecutive++
			if consecutive >= required {
				return nil
			}
		} else {
			if consecutive > 0 && onDrop != nil {
				onDrop(consecutive)
			}
			consecutive = 0
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if i < maxChecks {
			if err := sleepContext(ctx, interval); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("not stable: fewer than %d consecutive checks passed in %d", required, maxChecks)
}
