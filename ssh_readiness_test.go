package vcd

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestWaitForSSHReadiness_NoticesSSHWithinASecond(t *testing.T) {
	ready := newTestSSHServer(t, "secret")
	// Refuses connections at first, then forwards them to a working server.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	const upAfter = 1500 * time.Millisecond
	listening := make(chan error, 1)
	time.AfterFunc(upAfter, func() {
		l, err := net.Listen("tcp", addr)
		listening <- err
		if err != nil {
			return
		}
		t.Cleanup(func() { l.Close() })
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go forwardTo(c, ready)
		}
	})

	g := &InstanceGroup{log: testLogger()}
	g.settings.Password = "secret"
	g.settings.ProtocolPort = port
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, g.waitForSSHReadiness(ctx, "127.0.0.1"))
	require.NoError(t, <-listening)
	require.Less(t, time.Since(start), upAfter+1500*time.Millisecond, "checked every second")
}

// Quickly repeated wrong logins can get the runner banned (fail2ban) or the
// account locked (Windows), so a rejected login is retried more slowly.
func TestWaitForSSHReadiness_RejectedLoginIsRetriedSlowly(t *testing.T) {
	s := newTestSSHServer(t, "not set yet")
	var logs bytes.Buffer
	g := &InstanceGroup{log: hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: &logs})}
	g.settings.Password = "secret"
	g.settings.ProtocolPort = s.port
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, g.waitForSSHReadiness(ctx, s.host), context.DeadlineExceeded)
	require.Equal(t, 1, strings.Count(logs.String(), "SSH handshake failed"))
}

// Windows guest customization can refuse the password for many minutes and then
// reboot the VM, so only create_timeout may end the wait.
func TestWaitForSSHReadiness_WindowsWaitsAsLongAsTheCreateMay(t *testing.T) {
	old := sshReadinessTimeout
	sshReadinessTimeout = 50 * time.Millisecond
	defer func() { sshReadinessTimeout = old }()
	s := newTestSSHServer(t, "not set yet")

	for os, atLeast := range map[string]time.Duration{"windows": 500 * time.Millisecond, "linux": 0} {
		g := &InstanceGroup{log: testLogger()}
		g.settings.OS = os
		g.settings.Password = "secret"
		g.settings.ProtocolPort = s.port
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		start := time.Now()
		err := g.waitForSSHReadiness(ctx, s.host)
		took := time.Since(start)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded, os)
		require.GreaterOrEqual(t, took, atLeast, os)
		if os == "linux" {
			require.Less(t, took, 400*time.Millisecond, os)
		}
	}
}

// Windows locks the account after a few wrong logins, so a rejected one is not
// repeated soon, unless SSH goes away: that is the reboot that ends customization.
func TestWaitForSSHReadiness_WindowsAvoidsLockout(t *testing.T) {
	early, late := newTestSSHServer(t, "not set yet"), newTestSSHServer(t, "secret")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	serve := func(l net.Listener, s *testSSHServer) {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go forwardTo(c, s)
		}
	}
	go serve(l, early)
	const rebootAfter = 6500 * time.Millisecond // a retry every 5s would show
	listening := make(chan error, 1)
	time.AfterFunc(rebootAfter, func() {
		l.Close()
		time.Sleep(1500 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		listening <- err
		if err == nil {
			t.Cleanup(func() { l.Close() })
			serve(l, late)
		}
	})

	var logs bytes.Buffer
	g := &InstanceGroup{log: hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: &logs})}
	g.settings.OS = "windows"
	g.settings.Password = "secret"
	g.settings.ProtocolPort = l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, g.waitForSSHReadiness(ctx, "127.0.0.1"))
	require.NoError(t, <-listening)
	require.Less(t, time.Since(start), rebootAfter+5*time.Second, "tried again soon after the reboot")
	require.Equal(t, 1, strings.Count(logs.String(), "unable to authenticate"))
}
