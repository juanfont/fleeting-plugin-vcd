package vcd

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// testSSHServer accepts password auth and answers "exec" requests with a
// configured output and exit status, recording what it was sent.
type testSSHServer struct {
	host string
	port int

	mu       sync.Mutex
	commands []string
	stdins   []string
	output   string
	exitCode uint32
	delay    time.Duration
	refuse   string        // "session" or "exec": accept the login, then refuse this
	holdOpen time.Duration // keep the channel open after exit-status, like a background process holding stdout
}

func newTestSSHServer(t *testing.T, password string) *testSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if string(p) == password {
			return nil, nil
		}
		return nil, fmt.Errorf("denied")
	}}
	cfg.AddHostKey(signer)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	host, port, _ := net.SplitHostPort(l.Addr().String())
	s := &testSSHServer{host: host}
	s.port, _ = strconv.Atoi(port)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c, cfg)
		}
	}()
	return s
}

func (s *testSSHServer) set(output string, exitCode uint32, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.output, s.exitCode, s.delay = output, exitCode, delay
}

func (s *testSSHServer) calls() (commands, stdins []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...), append([]string(nil), s.stdins...)
}

func (s *testSSHServer) serve(c net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		s.mu.Lock()
		refuse := s.refuse
		s.mu.Unlock()
		if nc.ChannelType() != "session" || refuse == "session" {
			nc.Reject(ssh.UnknownChannelType, "")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for req := range chReqs {
				if req.Type != "exec" || refuse == "exec" {
					req.Reply(false, nil)
					continue
				}
				var payload struct{ Command string }
				_ = ssh.Unmarshal(req.Payload, &payload)
				req.Reply(true, nil)
				stdin, _ := io.ReadAll(ch)
				s.mu.Lock()
				s.commands = append(s.commands, payload.Command)
				s.stdins = append(s.stdins, string(stdin))
				out, code, delay, hold := s.output, s.exitCode, s.delay, s.holdOpen
				s.mu.Unlock()
				time.Sleep(delay)
				_, _ = ch.Write([]byte(out))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
				time.Sleep(hold)
				return
			}
		}()
	}
}

// forwardTo copies a connection to and from s.
func forwardTo(c net.Conn, s *testSSHServer) {
	defer c.Close()
	up, err := net.Dial("tcp", net.JoinHostPort(s.host, strconv.Itoa(s.port)))
	if err != nil {
		return
	}
	defer up.Close()
	go func() { _, _ = io.Copy(up, c) }()
	_, _ = io.Copy(c, up)
}
