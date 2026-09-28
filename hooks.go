package vcd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vmware/go-vcloud-director/v3/types/v56"
	"golang.org/x/crypto/ssh"
)

const (
	hookBeforeReady  = "before_ready"
	hookBeforeDelete = "before_delete"

	hookOutputLimit = 4096
)

var errNoSSHCredentials = errors.New("no static SSH credentials configured")

// hookTarget identifies the VM a hook runs on.
type hookTarget struct{ vAppName, vmName, ip string }

// runHook runs a lifecycle script on the target VM, bounded by timeout. A blank
// script does nothing. Without SSH credentials the hook is skipped.
func (g *InstanceGroup) runHook(ctx context.Context, hook, script string, timeout time.Duration, t hookTarget) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := map[string]string{
		"FLEETING_HOOK":           hook,
		"FLEETING_INSTANCE_GROUP": g.InstanceGroupName,
		"FLEETING_VAPP_NAME":      t.vAppName,
		"FLEETING_VM_NAME":        t.vmName,
		"FLEETING_IP":             t.ip,
	}
	start := time.Now()
	out, err := g.runRemoteScript(ctx, t.ip, script, env)
	took := time.Since(start)
	if errors.Is(err, errNoSSHCredentials) {
		HookRunsTotal.WithLabelValues(g.InstanceGroupName, hook, "skipped").Inc()
		g.log.Warn("skipping lifecycle hook: no static SSH credentials configured", "hook", hook, "vapp", t.vAppName)
		return nil
	}
	HookDuration.WithLabelValues(g.InstanceGroupName, hook).Observe(took.Seconds())
	if err != nil {
		HookRunsTotal.WithLabelValues(g.InstanceGroupName, hook, "failed").Inc()
		g.log.Warn("lifecycle hook failed", "hook", hook, "vapp", t.vAppName, "ip", t.ip,
			"took", took.Round(time.Millisecond), "error", err, "output", out)
		return fmt.Errorf("%s script: %w", hook, err)
	}
	HookRunsTotal.WithLabelValues(g.InstanceGroupName, hook, "ok").Inc()
	g.log.Info("lifecycle hook succeeded", "hook", hook, "vapp", t.vAppName,
		"took", took.Round(time.Millisecond), "output", out)
	return nil
}

// runRemoteScript runs script on the VM at ip over SSH, fed on stdin to the
// platform shell after a preamble that sets env. It returns the last
// hookOutputLimit bytes of combined output. A non-zero exit is an error.
func (g *InstanceGroup) runRemoteScript(ctx context.Context, ip, script string, env map[string]string) (string, error) {
	config, err := g.sshClientConfig()
	if err != nil {
		return "", err
	}
	if config == nil {
		return "", errNoSSHCredentials
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(g.sshPort()))
	conn, err := (&net.Dialer{Timeout: sshHandshakeTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	// Closing the connection is the only way to interrupt a running session.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		conn.Close()
		return "", ctxOr(ctx, err)
	}
	_ = conn.SetDeadline(time.Time{})
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return "", ctxOr(ctx, err)
	}
	defer session.Close()

	shell, preamble := g.scriptShell(env)
	out := &tailBuffer{limit: hookOutputLimit}
	session.Stdin = strings.NewReader(preamble + script + "\n")
	session.Stdout = out
	session.Stderr = out
	err = session.Run(shell)
	return out.String(), ctxOr(ctx, err)
}

// ctxOr prefers the context's error, so callers can tell a timeout apart.
func ctxOr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("%w (%v)", ctx.Err(), err)
	}
	return err
}

// scriptShell returns the command that reads a script on stdin and a preamble
// setting env, in the syntax of the VM's shell.
func (g *InstanceGroup) scriptShell(env map[string]string) (shell, preamble string) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	if g.isWindows() {
		for _, k := range keys {
			fmt.Fprintf(&b, "$env:%s = '%s'\n", k, strings.ReplaceAll(env[k], "'", "''"))
		}
		return "powershell -NoProfile -NonInteractive -Command -", b.String()
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s='%s'\n", k, strings.ReplaceAll(env[k], "'", `'\''`))
	}
	return "sh -s", b.String()
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

const (
	defaultBeforeReadyTimeout  = 5 * time.Minute
	defaultBeforeDeleteTimeout = 2 * time.Minute
)

// parsePositiveDuration parses an optional positive duration setting.
func parsePositiveDuration(name, value string, def time.Duration) (time.Duration, error) {
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}
	return d, nil
}

// beforeDelete runs before_delete_script on a VM about to be deleted. It is
// best effort and bounded by before_delete_timeout: failures are logged and
// never block the delete. Instances with no known IP (leftovers) have their
// address looked up first; a VM that is not powered on is skipped.
func (g *InstanceGroup) beforeDelete(ctx context.Context, inst Instance) {
	if strings.TrimSpace(g.BeforeDeleteScript) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, g.beforeDeleteTimeout)
	defer cancel()

	t := hookTarget{vAppName: inst.Name, vmName: inst.VMName, ip: inst.IPAddress}
	if t.ip == "" {
		lookup := g.vmAddress
		if lookup == nil {
			lookup = g.lookupVMAddress
		}
		type address struct {
			vmName, ip string
			poweredOn  bool
			err        error
		}
		// The vCD SDK takes no context; stop waiting when ctx ends.
		res := make(chan address, 1)
		go func() {
			vmName, ip, poweredOn, err := lookup(inst.ID)
			res <- address{vmName, ip, poweredOn, err}
		}()
		var a address
		select {
		case a = <-res:
		case <-ctx.Done():
			a.err = ctx.Err()
		}
		if a.err != nil || !a.poweredOn || a.ip == "" {
			HookRunsTotal.WithLabelValues(g.InstanceGroupName, hookBeforeDelete, "skipped").Inc()
			g.log.Info("skipping before_delete hook: VM not reachable", "vapp", inst.Name,
				"powered_on", a.poweredOn, "ip", a.ip, "error", a.err)
			return
		}
		t.vmName, t.ip = a.vmName, a.ip
	}
	_ = g.runHook(ctx, hookBeforeDelete, g.BeforeDeleteScript, g.beforeDeleteTimeout, t)
}

// lookupVMAddress reads the name, primary IP and power state of a vApp's VM.
func (g *InstanceGroup) lookupVMAddress(href string) (vmName, ip string, poweredOn bool, err error) {
	vm, err := g.getVMFromVAppHREF(href)
	if err != nil {
		return "", "", false, err
	}
	ip, _ = getPrimaryIPAddress(vm)
	return vm.VM.Name, ip, types.VAppStatuses[vm.VM.Status] == "POWERED_ON", nil
}
