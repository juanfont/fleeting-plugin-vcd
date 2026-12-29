package vcd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	client, _, closeClient, err := g.dialSSH(ctx, ip)
	if err != nil {
		return "", err
	}
	defer closeClient()

	command, stdin, err := g.scriptInvocation(script, env)
	if err != nil {
		return "", err
	}
	out := &tailBuffer{limit: hookOutputLimit}
	err = runSessionScript(client, command, stdin, out)
	return out.String(), ctxOr(ctx, err)
}

// dialSSH logs in to the VM at ip. The connection, also returned for setting
// deadlines, is closed when ctx ends or by calling closeClient.
func (g *InstanceGroup) dialSSH(ctx context.Context, ip string) (client *ssh.Client, conn net.Conn, closeClient func(), err error) {
	config, err := g.sshClientConfig()
	if err != nil {
		return nil, nil, nil, err
	}
	if config == nil {
		return nil, nil, nil, errNoSSHCredentials
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(g.sshPort()))
	conn, err = (&net.Dialer{Timeout: sshHandshakeTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, nil, err
	}
	// Closing the connection is the only way to interrupt a running session.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	handshakeTimeout := sshHandshakeTimeout
	if g.isWindows() {
		handshakeTimeout = time.Minute // just customized, it can be very busy
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		stop()
		conn.Close()
		return nil, nil, nil, ctxOr(ctx, err)
	}
	_ = conn.SetDeadline(time.Time{})
	client = ssh.NewClient(sc, chans, reqs)
	return client, conn, func() { stop(); client.Close() }, nil
}

// exitOutputGrace is how long output is still collected after the script has
// exited. A background process started by the script can keep stdout open
// indefinitely; the script's own exit status is what counts.
const exitOutputGrace = 2 * time.Second

// runSessionScript runs command on a new session with stdin as its input. It
// returns when the remote command's exit status arrives, instead of when the
// channel closes as ssh.Session.Run does.
func runSessionScript(client *ssh.Client, command, stdin string, out io.Writer) error {
	// stdout and stderr are copied concurrently; a writer like bytes.Buffer
	// (whose ReadFrom io.Copy would use) loses output without this lock.
	out = &lockedWriter{w: out}
	ch, reqs, err := client.OpenChannel("session", nil)
	if err != nil {
		return err
	}
	defer ch.Close()
	ok, err := ch.SendRequest("exec", true, ssh.Marshal(struct{ Command string }{command}))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("remote refused to run %q", command)
	}
	go func() {
		_, _ = io.Copy(ch, strings.NewReader(stdin))
		_ = ch.CloseWrite()
	}()
	copied := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(out, ch); copied <- struct{}{} }()
	go func() { _, _ = io.Copy(out, ch.Stderr()); copied <- struct{}{} }()

	for req := range reqs {
		switch req.Type {
		case "exit-status":
			var st struct{ Status uint32 }
			if err := ssh.Unmarshal(req.Payload, &st); err != nil {
				return fmt.Errorf("bad exit status: %w", err)
			}
			waitOutput(copied, exitOutputGrace)
			if st.Status != 0 {
				return fmt.Errorf("script exited with status %d", st.Status)
			}
			return nil
		case "exit-signal":
			var sig struct {
				Signal     string
				CoreDumped bool
				Error      string
				Lang       string
			}
			_ = ssh.Unmarshal(req.Payload, &sig)
			waitOutput(copied, exitOutputGrace)
			return fmt.Errorf("script killed by signal %s", sig.Signal)
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
	return errors.New("session closed without an exit status")
}

// waitOutput waits for both output copies to finish, or for grace to pass.
func waitOutput(copied <-chan struct{}, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-copied:
		case <-timer.C:
			return
		}
	}
}

// ctxOr prefers the context's error, so callers can tell a timeout apart.
func ctxOr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("%w (%v)", ctx.Err(), err)
	}
	return err
}

// scriptInvocation returns the exec command and stdin that run script with env
// set on the VM.
//
// Linux: the script goes to `sh -s` on stdin after an export preamble.
//
// Windows: `powershell -Command -` runs stdin line by line and can exit 0
// after a failing line, so the command is windowsHookBootstrap itself (the
// OpenSSH default shell must be PowerShell) and stdin carries the env and the
// script as one base64 JSON line.
func (g *InstanceGroup) scriptInvocation(script string, env map[string]string) (command, stdin string, err error) {
	if g.isWindows() {
		payload, err := json.Marshal(struct {
			Env    map[string]string `json:"env"`
			Script string            `json:"script"`
		}{env, script})
		if err != nil {
			return "", "", err
		}
		return windowsHookBootstrap, base64.StdEncoding.EncodeToString(payload) + "\n", nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s='%s'\n", k, strings.ReplaceAll(env[k], "'", `'\''`))
	}
	return "sh -s", b.String() + script + "\n", nil
}

// windowsHookBootstrap runs in the VM's default PowerShell (5.1+). It reads
// {env, script} from stdin, sets env, and runs the script one top-level
// statement at a time in a single scope: a parse error exits 2 before anything
// runs, a failing cmdlet exits 1 (ErrorActionPreference Stop), a native
// command's non-zero exit code is returned as is, and an explicit `exit N`
// keeps N. Output is written and flushed per statement so nothing is lost
// when the script exits.
const windowsHookBootstrap = `$ProgressPreference = 'SilentlyContinue'
$fleetingOut = [Console]::Out
function fleetingEmit($fleetingO) { foreach ($fleetingL in @($fleetingO | Out-String -Stream -Width 4096)) { $fleetingOut.WriteLine($fleetingL.TrimEnd()) }; $fleetingOut.Flush() }
$fleetingIn = ([Console]::In.ReadToEnd()).Trim()
$fleetingP = ConvertFrom-Json ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($fleetingIn)))
foreach ($fleetingKV in $fleetingP.env.PSObject.Properties) { [Environment]::SetEnvironmentVariable($fleetingKV.Name, [string]$fleetingKV.Value, 'Process') }
$fleetingErrs = $null
$fleetingAst = [System.Management.Automation.Language.Parser]::ParseInput([string]$fleetingP.script, [ref]$null, [ref]$fleetingErrs)
if ($fleetingErrs.Count -gt 0) { [Console]::Error.WriteLine('parse error: ' + ($fleetingErrs | Out-String)); [Console]::Error.Flush(); exit 2 }
$ErrorActionPreference = 'Stop'
try {
  foreach ($fleetingStmt in $fleetingAst.EndBlock.Statements) {
    $global:LASTEXITCODE = 0
    $fleetingR = . ([scriptblock]::Create($fleetingStmt.Extent.Text))
    if ($null -ne $fleetingR) { fleetingEmit $fleetingR }
    if ($LASTEXITCODE -ne 0) { [Console]::Error.WriteLine("command failed with exit code $LASTEXITCODE"); [Console]::Error.Flush(); exit $LASTEXITCODE }
  }
} catch { [Console]::Error.WriteLine(($_ | Out-String)); [Console]::Error.Flush(); exit 1 }
$fleetingOut.Flush()
exit 0`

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

// lockedWriter serializes writes and hides any ReadFrom of the wrapped writer.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
