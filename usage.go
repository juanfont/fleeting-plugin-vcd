package vcd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Job usage: what each CI job really used of its VM.
//
// The plugin is not told which job runs where, but GitLab Runner labels the job's
// containers. A small sampler runs on every VM over a dedicated SSH session and
// streams its readings, so nothing is lost when the VM is deleted right after the
// job. All of it is best effort: it never delays or fails a create, a job or a
// delete.
//
// A job can control its VM and send anything, so readings are checked and limited.
// A job can still misreport its own usage.

const (
	usageLoginTimeout = 10 * time.Second
	// A Windows VM can still be very busy when customization ends. Its create takes
	// many minutes anyway.
	usageLoginTimeoutWindows = 2 * time.Minute
	usageStallLimit          = 5 * time.Minute // without a sample before giving up on a VM
	usageStopTimeout         = 2 * time.Second
	usageMinSamples          = 5 // fewer say little about a job's peaks

	usageMaxJobsPerVM     = 1000
	usageMaxProjects      = 2000 // project labels per instance group; the rest are "other"
	usageMaxProjectsPerVM = 20
)

// usageSampler prints a reading every 2 seconds: uptime, CPU time used (us), total
// and available memory, used and total disk (KB), and the distinct jobs that have
// a container, or "?" if Docker did not answer. It ends when the SSH session does,
// because it can no longer write.
//
// CPU time comes from the control groups. /proc/stat, like the root group of
// cgroup v2, counts timer ticks, and VMs on a busy host lose ticks: it showed 0.6
// CPUs for a container that used 0.93. It is only the last resort.
const usageSampler = `p=com.gitlab.gitlab-runner
f="{{.Label \"$p.job.id\"}}|{{.Label \"$p.project.id\"}}|{{.Label \"$p.pipeline.id\"}}|{{.Label \"$p.job.url\"}}"
d=/var/lib/docker; [ -d $d ] || d=/
cpu() {
  t=0
  if [ -r /sys/fs/cgroup/cpuacct/cpuacct.usage ]; then read -r n </sys/fs/cgroup/cpuacct/cpuacct.usage; echo $((n/1000)); return; fi
  for g in /sys/fs/cgroup/*/cpu.stat; do
    [ -r "$g" ] && read -r k n <"$g" && [ "$k" = usage_usec ] && t=$((t+n))
  done
  if [ $t = 0 ]; then read -r _ c1 c2 c3 _ _ c6 c7 c8 _ </proc/stat; t=$(((c1+c2+c3+c6+c7+c8)*10000)); fi
  echo $t
}
while :; do
  read -r up _ </proc/uptime
  c=$(cpu)
  while read -r k v _; do case $k in MemTotal:) mt=$v;; MemAvailable:) ma=$v; break;; esac; done </proc/meminfo
  set -- $(df -Pk $d 2>/dev/null </dev/null | tail -n 1)
  if j=$(timeout 10 docker ps --filter label=$p.job.id --format "$f" 2>/dev/null </dev/null); then j=$(printf '%s\n' "$j" | sort -u | tr '\n' ' '); else j='?'; fi
  echo "$up $c $mt $ma ${3:-0} ${2:-0} $j" || exit 0
  sleep 2
done
`

// usageSamplerWindows prints the same readings from a Windows VM. It is run by
// PowerShell 5.1 or later as the SSH command itself, see windowsHookBootstrap.
// Numbers are formatted by hand because the VM's locale may use decimal commas.
// Docker gets its template in backquotes: PowerShell 5.1 and 7 pass double quotes
// to programs differently.
//
// Windows does not end the sampler with its SSH session, and .NET hides that a pipe
// is closed, so it writes with WriteFile and exits when that fails.
//
// CPU time includes process-isolated containers, which run on the VM's own kernel,
// but not Hyper-V isolated ones.
var usageSamplerWindows = strings.ReplaceAll(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Add-Type -TypeDefinition @'
using System; using System.Runtime.InteropServices;
public static class FleetingUsage {
  [StructLayout(LayoutKind.Sequential)] struct Mem { public uint Length, Load; public ulong Total, Avail, d1, d2, d3, d4, d5; }
  [DllImport("kernel32.dll")] static extern bool GetSystemTimes(out long idle, out long kernel, out long user);
  [DllImport("kernel32.dll")] static extern bool GlobalMemoryStatusEx(ref Mem m);
  [DllImport("kernel32.dll")] static extern IntPtr GetStdHandle(int n);
  [DllImport("kernel32.dll")] static extern bool WriteFile(IntPtr h, byte[] b, int n, out int written, IntPtr o);
  public static bool Print(string line) {
    byte[] b = System.Text.Encoding.ASCII.GetBytes(line + "\n"); int n;
    return WriteFile(GetStdHandle(-11), b, b.Length, out n, IntPtr.Zero);
  }
  public static string Read() {
    long i, k, u; GetSystemTimes(out i, out k, out u);
    Mem m = new Mem(); m.Length = (uint)Marshal.SizeOf(m); GlobalMemoryStatusEx(ref m);
    long ms = (long)(System.Diagnostics.Stopwatch.GetTimestamp() * 1000.0 / System.Diagnostics.Stopwatch.Frequency);
    return (ms / 1000) + "." + (ms % 1000).ToString("000") + " " + ((k + u - i) / 10) + " " + (m.Total / 1024) + " " + (m.Avail / 1024);
  }
}
'@
$p = 'com.gitlab.gitlab-runner'
$f = (@('job.id', 'project.id', 'pipeline.id', 'job.url') | ForEach-Object { '{{.Label ~' + $p + '.' + $_ + '~}}' }) -join '|'
$i = New-Object Diagnostics.ProcessStartInfo 'docker', ('ps --filter label=' + $p + '.job.id --format "' + $f + '"')
$i.UseShellExecute = $false
$i.RedirectStandardOutput = $true
$i.RedirectStandardError = $true
$i.RedirectStandardInput = $true
$c = New-Object IO.DriveInfo $env:SystemDrive
while ($true) {
  $j = '?'
  try {
    $d = [Diagnostics.Process]::Start($i)
    $d.StandardInput.Close()
    $o = $d.StandardOutput.ReadToEndAsync()
    $e = $d.StandardError.ReadToEndAsync()
    if (-not $d.WaitForExit(10000)) { $d.Kill() }
    elseif ($d.ExitCode -eq 0) { $j = (($o.Result -split '\s+') | Where-Object { $_ } | Sort-Object -Unique) -join ' ' }
  } catch { }
  finally { if ($d) { $d.StandardOutput.Close(); $d.StandardError.Close(); $d.Dispose(); $d = $null } }
  if (-not [FleetingUsage]::Print([FleetingUsage]::Read() + ' ' + [long](($c.TotalSize - $c.TotalFreeSpace) / 1024) + ' ' + [long]($c.TotalSize / 1024) + ' ' + $j)) { exit 0 }
  Start-Sleep -Seconds 2
}`, "~", "`")

// jobUsage is one line of the job usage file.
type jobUsage struct {
	FinishedAt    time.Time `json:"finished_at"`
	Host          string    `json:"host"` // where the plugin runs
	InstanceGroup string    `json:"instance_group"`
	VM            string    `json:"vm"`
	JobID         string    `json:"job_id"`
	ProjectID     string    `json:"project_id"`
	Project       string    `json:"project"`
	PipelineID    string    `json:"pipeline_id"`
	JobURL        string    `json:"job_url"`
	Seconds       float64   `json:"seconds"`
	CPUs          int       `json:"cpus"`
	CPUAvg        float64   `json:"cpu_avg"`
	CPUP95        float64   `json:"cpu_p95"`
	CPUMax        float64   `json:"cpu_max"`
	MemoryMB      int64     `json:"memory_mb"`
	MemoryAvgMB   float64   `json:"memory_avg_mb"`
	MemoryPeakMB  int64     `json:"memory_peak_mb"`
	DiskGB        float64   `json:"disk_gb"`
	DiskPeakGB    float64   `json:"disk_peak_gb"`
	Samples       int       `json:"samples"`
	LowData       bool      `json:"low_data"` // too little seen of the job to judge its peaks
}

var (
	usageID          = regexp.MustCompile(`^[0-9]{1,19}$`)
	usageProjectPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

type usageJob struct{ id, projectID, pipelineID, url string }

// project returns the project's path, or its ID if the job URL does not have it.
func (j usageJob) project() string {
	path, _, ok := strings.Cut(j.url, "/-/jobs/")
	if _, rest, found := strings.Cut(path, "://"); ok && found {
		if _, project, found := strings.Cut(rest, "/"); found && len(project) <= 255 && usageProjectPath.MatchString(project) {
			return project
		}
	}
	return j.projectID
}

type usageSample struct {
	uptime              float64 // seconds
	cpu                 int64   // microseconds of CPU time since boot
	memUsed             int64   // KB
	diskUsed, diskTotal int64   // KB
	jobs                []usageJob
	jobsKnown           bool
}

func parseUsageSample(line string) (usageSample, error) {
	f := strings.Fields(line)
	if len(f) < 6 {
		return usageSample{}, fmt.Errorf("bad usage sample %q", line)
	}
	uptime, err := strconv.ParseFloat(f[0], 64)
	if err != nil || !(uptime >= 0 && uptime <= math.MaxInt32) { // also rejects NaN
		return usageSample{}, fmt.Errorf("bad usage sample %q", line)
	}
	var n [5]int64
	for i := range n {
		if n[i], err = strconv.ParseInt(f[i+1], 10, 64); err != nil || n[i] < 0 {
			return usageSample{}, fmt.Errorf("bad usage sample %q", line)
		}
	}
	if n[2] > n[1] {
		return usageSample{}, fmt.Errorf("bad usage sample %q", line)
	}
	s := usageSample{uptime: uptime, cpu: n[0], memUsed: n[1] - n[2], diskUsed: n[3], diskTotal: n[4], jobsKnown: true}
	for _, field := range f[6:] {
		if field == "?" {
			s.jobsKnown = false
			continue
		}
		if p := strings.SplitN(field, "|", 4); len(p) == 4 && usageID.MatchString(p[0]) && usageID.MatchString(p[1]) &&
			(p[2] == "" || usageID.MatchString(p[2])) && len(p[3]) <= 2048 {
			s.jobs = append(s.jobs, usageJob{id: p[0], projectID: p[1], pipelineID: p[2], url: p[3]})
		}
	}
	return s, nil
}

// usageTracker turns a VM's samples into one jobUsage per job. Its memory use
// does not grow with the length of a job.
type usageTracker struct {
	size vmSize
	emit func(jobUsage)
	// started, if set, is called when a job is first seen.
	started func(usageJob)
	// shared holds jobs that were seen next to another one. Their usage cannot be
	// told apart, so they are never reported.
	shared map[string]bool
	now    func() time.Time // nil means time.Now

	active     bool
	cutShort   bool // the connection was lost during the job
	job        usageJob
	last       usageSample
	startedAt  time.Time
	lastAt     time.Time
	samples    int
	seconds    float64
	cpuSeconds float64
	cpuMax     float64
	cpuTime    [101]float64 // seconds spent at each CPU percentage
	memSeconds float64      // KB x seconds
	memPeak    int64
	diskPeak   int64
}

func (t *usageTracker) add(s usageSample) {
	switch {
	case !s.jobsKnown:
		if !t.active {
			return
		}
	case len(s.jobs) > 1:
		if t.shared == nil {
			t.shared = map[string]bool{}
		}
		for _, job := range s.jobs {
			if len(t.shared) < usageMaxJobsPerVM {
				t.shared[job.id] = true
			}
		}
		t.active = false
		return
	case len(s.jobs) == 0:
		return // the job is between two stages, or over
	case t.shared[s.jobs[0].id] || len(t.shared) >= usageMaxJobsPerVM:
		t.finish()
		return
	case !t.active || s.jobs[0].id != t.job.id:
		t.finish()
		*t = usageTracker{
			size: t.size, emit: t.emit, started: t.started, shared: t.shared, now: t.now,
			active: true, job: s.jobs[0], last: s, startedAt: t.clock(),
		}
		if t.started != nil {
			t.started(t.job)
		}
	}

	t.samples++
	t.lastAt = t.clock()
	s.memUsed = min(s.memUsed, t.size.memoryMB*1024)
	t.memPeak = max(t.memPeak, s.memUsed)
	t.diskPeak = max(t.diskPeak, s.diskUsed)
	elapsed, cpuSeconds := s.uptime-t.last.uptime, float64(s.cpu-t.last.cpu)/1e6
	t.last = s
	if elapsed <= 0 || cpuSeconds < 0 {
		return // the first sample, or the VM has rebooted
	}
	if t.seconds+elapsed > (t.lastAt.Sub(t.startedAt) + usageStallLimit).Seconds() {
		return // uptime cannot run ahead of our clock, give or take a stall
	}
	cpus := min(cpuSeconds/elapsed, float64(t.size.cpus))
	percent := 0
	if t.size.cpus > 0 {
		percent = int(math.Ceil(cpus / float64(t.size.cpus) * 100))
	}
	t.seconds += elapsed
	t.cpuSeconds += cpus * elapsed
	t.cpuMax = max(t.cpuMax, cpus)
	t.cpuTime[percent] += elapsed
	t.memSeconds += float64(s.memUsed) * elapsed
}

func (t *usageTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// finish reports the current job, if there is one.
func (t *usageTracker) finish() {
	if !t.active {
		return
	}
	t.active = false
	u := jobUsage{
		FinishedAt: t.lastAt.UTC().Truncate(time.Second),
		JobID:      t.job.id, ProjectID: t.job.projectID, Project: t.job.project(), PipelineID: t.job.pipelineID, JobURL: t.job.url,
		Seconds: round2(t.seconds), CPUs: t.size.cpus, MemoryMB: t.size.memoryMB,
		CPUMax: round2(t.cpuMax), MemoryPeakMB: t.memPeak / 1024,
		DiskGB: round2(float64(t.last.diskTotal) / (1 << 20)), DiskPeakGB: round2(float64(t.diskPeak) / (1 << 20)),
		Samples: t.samples, LowData: t.samples < usageMinSamples || t.cutShort,
	}
	if t.seconds > 0 {
		u.CPUAvg = round2(t.cpuSeconds / t.seconds)
		u.MemoryAvgMB = round2(t.memSeconds / t.seconds / 1024)
		var below float64
		for percent, seconds := range t.cpuTime {
			if below += seconds; below >= 0.95*t.seconds {
				u.CPUP95 = round2(float64(percent) / 100 * float64(t.size.cpus))
				break
			}
		}
	}
	t.emit(u)
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// usageCollectors are the running samplers, one per VM.
type usageCollectors struct {
	mu           sync.Mutex
	running      map[string]*usageCollector // by vApp HREF
	fileMu       sync.Mutex
	loginTimeout time.Duration // zero means the default, see usageLoginLimit
	projectsMu   sync.Mutex
	projects     map[string]bool // that have a metrics label
}

type usageCollector struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (g *InstanceGroup) collectsJobUsage() bool {
	return g.JobUsageFile != "" || g.JobUsageProjectMetrics
}

// startJobUsage logs in to a VM that is about to be offered for jobs and starts
// sampling it. This is the only login: a job can take over its VM's SSH server,
// and the address of a deleted VM can be reused, so reconnecting later could hand
// the password to someone else.
func (g *InstanceGroup) startJobUsage(vm *createResult, size vmSize) {
	if !g.collectsJobUsage() {
		return
	}
	// The VM exists by now: a panic would make its create fail and lose track of it.
	defer func() {
		if r := recover(); r != nil {
			g.log.Error("panic while starting to collect job usage", "panic", r, "vapp", vm.VAppName)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	expire := time.AfterFunc(g.usageLoginLimit(), cancel)
	conn, lines, closeClient, err := g.startUsageSampler(ctx, vm.IPAddress)
	if !expire.Stop() || err != nil {
		cancel()
		if err == nil {
			closeClient()
		}
		g.log.Warn("cannot collect job usage from this VM", "vapp", vm.VAppName, "error", err)
		return
	}
	c := &usageCollector{cancel: cancel, done: make(chan struct{})}
	g.usage.mu.Lock()
	defer g.usage.mu.Unlock()
	if g.usage.running == nil {
		g.usage.running = map[string]*usageCollector{}
	}
	g.usage.running[vm.VAppHREF] = c
	go func() {
		defer close(c.done)
		defer func() { // a VM deleted outside the plugin is never stopped
			g.usage.mu.Lock()
			defer g.usage.mu.Unlock()
			if g.usage.running[vm.VAppHREF] == c {
				delete(g.usage.running, vm.VAppHREF)
			}
		}()
		defer cancel()
		defer closeClient()
		defer func() {
			if r := recover(); r != nil {
				g.log.Error("panic while collecting job usage", "panic", r, "vapp", vm.VAppName)
			}
		}()
		g.collectJobUsage(ctx, vm, size, conn, lines)
	}()
}

// usageLoginLimit is the longest a VM may hold up its create to start sampling.
func (g *InstanceGroup) usageLoginLimit() time.Duration {
	switch {
	case g.usage.loginTimeout != 0:
		return g.usage.loginTimeout
	case g.isWindows():
		return usageLoginTimeoutWindows
	default:
		return usageLoginTimeout
	}
}

// stopJobUsage stops sampling a VM and reports the job it was running.
func (g *InstanceGroup) stopJobUsage(href string) {
	g.usage.mu.Lock()
	c := g.usage.running[href]
	delete(g.usage.running, href)
	g.usage.mu.Unlock()
	if c == nil {
		return
	}
	c.cancel()
	select {
	case <-c.done:
	case <-time.After(usageStopTimeout):
		g.log.Warn("job usage of a VM was not written in time", "href", href)
	}
}

// stopAllJobUsage reports whatever is still being measured at shutdown.
func (g *InstanceGroup) stopAllJobUsage() {
	g.usage.mu.Lock()
	var hrefs []string
	for href := range g.usage.running {
		hrefs = append(hrefs, href)
	}
	g.usage.mu.Unlock()
	for _, href := range hrefs {
		g.stopJobUsage(href)
	}
}

// startUsageSampler runs the sampler on the VM and returns its output.
func (g *InstanceGroup) startUsageSampler(ctx context.Context, ip string) (conn net.Conn, lines io.Reader, closeClient func(), err error) {
	client, conn, hangUp, err := g.dialSSH(ctx, ip)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		if err != nil {
			hangUp()
		}
	}()
	session, err := client.NewSession()
	if err != nil {
		return nil, nil, nil, err
	}
	command := usageSamplerWindows
	if !g.isWindows() {
		command = "sh -s"
		session.Stdin = strings.NewReader(usageSampler)
	}
	if lines, err = session.StdoutPipe(); err != nil {
		return nil, nil, nil, err
	}
	if err = session.Start(command); err != nil {
		return nil, nil, nil, err
	}
	return conn, lines, hangUp, nil
}

// collectJobUsage follows the sampler until the VM is deleted or unreachable.
func (g *InstanceGroup) collectJobUsage(ctx context.Context, vm *createResult, size vmSize, conn net.Conn, out io.Reader) {
	records := 0
	projects := map[string]bool{}
	label := func(project string) string {
		if !g.JobUsageProjectMetrics {
			return ""
		}
		if !projects[project] {
			if len(projects) >= usageMaxProjectsPerVM {
				return "other"
			}
			projects[project] = true
		}
		return g.usageProjectLabel(project)
	}
	if !g.JobUsageProjectMetrics {
		g.createJobUsageSeries("")
	}
	tracker := &usageTracker{
		size:    size,
		started: func(job usageJob) { g.createJobUsageSeries(label(job.project())) },
		emit: func(u jobUsage) {
			if records++; records <= usageMaxJobsPerVM {
				g.recordJobUsage(vm, u, label(u.Project))
			} else if records == usageMaxJobsPerVM+1 {
				g.log.Warn("too many jobs reported by one VM, ignoring the rest", "vapp", vm.VAppName, "limit", usageMaxJobsPerVM)
			}
		},
	}
	defer tracker.finish()

	dockerWarned := false
	_ = conn.SetDeadline(time.Now().Add(usageStallLimit))
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		_ = conn.SetDeadline(time.Now().Add(usageStallLimit))
		s, err := parseUsageSample(lines.Text())
		if err != nil {
			g.log.Debug("ignoring job usage sample", "error", err)
			continue
		}
		if !s.jobsKnown && !tracker.active && !dockerWarned {
			dockerWarned = true
			g.log.Warn("cannot list job containers on the VM, its jobs may not be measured", "vapp", vm.VAppName)
		}
		tracker.add(s)
	}
	if ctx.Err() == nil {
		tracker.cutShort = true
		g.log.Warn("lost the job usage connection to a VM, the rest of its jobs is not measured", "vapp", vm.VAppName, "error", lines.Err())
	}
}

// createJobUsageSeries makes the metrics of a project appear, at zero, when its
// first job starts. Prometheus does not count the first value of a new series, so
// that job would otherwise be missing.
func (g *InstanceGroup) createJobUsageSeries(project string) {
	for _, c := range []*prometheus.CounterVec{JobUsageJobsTotal, JobUsageDurationTotal, JobUsageCPUAllocatedTotal,
		JobUsageCPUUsedTotal, JobUsageMemoryAllocatedTotal, JobUsageMemoryUsedTotal} {
		c.WithLabelValues(g.InstanceGroupName, project)
	}
	JobUsageCPUP95Ratio.WithLabelValues(g.InstanceGroupName, project)
	JobUsageMemoryPeakRatio.WithLabelValues(g.InstanceGroupName, project)
}

// recordJobUsage adds a finished job to the metrics and the job usage file.
func (g *InstanceGroup) recordJobUsage(vm *createResult, u jobUsage, project string) {
	u.InstanceGroup, u.VM = g.InstanceGroupName, vm.VAppName
	u.Host, _ = os.Hostname()

	JobUsageJobsTotal.WithLabelValues(g.InstanceGroupName, project).Inc()
	JobUsageDurationTotal.WithLabelValues(g.InstanceGroupName, project).Add(u.Seconds)
	JobUsageCPUAllocatedTotal.WithLabelValues(g.InstanceGroupName, project).Add(float64(u.CPUs) * u.Seconds)
	JobUsageCPUUsedTotal.WithLabelValues(g.InstanceGroupName, project).Add(u.CPUAvg * u.Seconds)
	JobUsageMemoryAllocatedTotal.WithLabelValues(g.InstanceGroupName, project).Add(float64(u.MemoryMB) * (1 << 20) * u.Seconds)
	JobUsageMemoryUsedTotal.WithLabelValues(g.InstanceGroupName, project).Add(u.MemoryAvgMB * (1 << 20) * u.Seconds)
	if !u.LowData && u.CPUs > 0 && u.MemoryMB > 0 {
		JobUsageCPUP95Ratio.WithLabelValues(g.InstanceGroupName, project).Observe(u.CPUP95 / float64(u.CPUs))
		JobUsageMemoryPeakRatio.WithLabelValues(g.InstanceGroupName, project).Observe(float64(u.MemoryPeakMB) / float64(u.MemoryMB))
	}

	if g.JobUsageFile == "" {
		return
	}
	if err := g.appendJobUsage(u); err != nil {
		g.log.Warn("writing job usage failed", "error", err, "job", u.JobID)
	}
}

// usageProjectLabel keeps the number of metric series bounded.
func (g *InstanceGroup) usageProjectLabel(project string) string {
	g.usage.projectsMu.Lock()
	defer g.usage.projectsMu.Unlock()
	if !g.usage.projects[project] {
		if len(g.usage.projects) >= usageMaxProjects {
			return "other"
		}
		if g.usage.projects == nil {
			g.usage.projects = map[string]bool{}
		}
		g.usage.projects[project] = true
	}
	return project
}

// appendJobUsage writes one line. The file is opened every time, so it can be
// rotated, and written with a single call, so runners can share it.
func (g *InstanceGroup) appendJobUsage(u jobUsage) error {
	line, err := json.Marshal(u)
	if err != nil {
		return err
	}
	g.usage.fileMu.Lock()
	defer g.usage.fileMu.Unlock()
	f, err := openJobUsageFile(g.JobUsageFile)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func openJobUsageFile(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
}
