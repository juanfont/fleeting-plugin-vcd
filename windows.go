package vcd

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Windows guest customization can reboot a VM after SSH first answers, so a
// Windows VM is only considered reachable once its SSH port has answered on
// windowsStableChecks consecutive checks: 15 checks 20s apart, restarting on
// any drop, giving up after 50 checks. Variables so tests can shrink them.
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
	err := waitForStable(ctx, windowsStableChecks, windowsStableMaxChecks, windowsStableInterval,
		func(ctx context.Context) bool {
			conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return false
			}
			conn.Close()
			return true
		})
	if err != nil {
		return fmt.Errorf("windows VM %s: %w", addr, err)
	}
	g.log.Info("Windows VM is stable", "addr", addr)
	return nil
}

// waitForStable calls probe every interval until it succeeds required times in
// a row. A failure restarts the count. It gives up after maxChecks probes.
func waitForStable(ctx context.Context, required, maxChecks int, interval time.Duration, probe func(context.Context) bool) error {
	consecutive := 0
	for i := 1; i <= maxChecks; i++ {
		if probe(ctx) {
			consecutive++
			if consecutive >= required {
				return nil
			}
		} else {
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
