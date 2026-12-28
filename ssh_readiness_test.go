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
