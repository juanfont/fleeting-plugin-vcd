package vcd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

const (
	usageJobA = "7|70|700|https://gitlab.example.com/team/docs/-/jobs/7"
	usageJobB = "8|80|800|https://gitlab.example.com/team/sub/firmware/-/jobs/8"
)

// usageLine is a sampler line from a 4-CPU VM with 8000 MB of memory. busy is
// the CPU time used since boot in hundredths of a second.
func usageLine(uptime float64, busy, usedMB int64, jobs string) string {
	return fmt.Sprintf("%.2f %d %d %d 5242880 104857600 %s", uptime, busy*10000, 8000*1024, (8000-usedMB)*1024, jobs)
}

func trackUsage(t *testing.T, lines ...string) []jobUsage {
	t.Helper()
	var got []jobUsage
	clock := time.Now()
	tr := &usageTracker{size: vmSize{cpus: 4, memoryMB: 8000}, emit: func(u jobUsage) { got = append(got, u) }, now: func() time.Time { return clock }}
	start := clock
	for _, l := range lines {
		s, err := parseUsageSample(l)
		require.NoError(t, err)
		if at := start.Add(time.Duration(s.uptime * float64(time.Second))); at.After(clock) {
			clock = at
		}
		tr.add(s)
	}
	tr.finish()
	return got
}

func TestUsage_MeasuresOneJob(t *testing.T) {
	lines := []string{usageLine(98, 5000, 7000, "")} // the VM before the job does not count
	busy := int64(5000)
	for i := 0; i <= 10; i++ {
		used := int64(1000)
		if i == 5 {
			used = 3000
		}
		lines = append(lines, usageLine(100+float64(i)*2, busy, used, usageJobA))
		busy += 200 // 1 of 4 CPUs
	}
	lines = append(lines, usageLine(130, busy, 7000, ""))
	got := trackUsage(t, lines...)
	require.Len(t, got, 1)
	u := got[0]
	require.Equal(t, "7", u.JobID)
	require.Equal(t, "70", u.ProjectID)
	require.Equal(t, "700", u.PipelineID)
	require.Equal(t, "team/docs", u.Project)
	require.InDelta(t, 20, u.Seconds, 0.01)
	require.InDelta(t, 1, u.CPUAvg, 0.01)
	require.InDelta(t, 1, u.CPUP95, 0.05)
	require.EqualValues(t, 3000, u.MemoryPeakMB)
	require.InDelta(t, 1200, u.MemoryAvgMB, 1)
	require.EqualValues(t, 5, u.DiskPeakGB)
	require.Equal(t, 11, u.Samples)
	require.False(t, u.LowData)
}

func TestUsage_P95IgnoresAShortBurst(t *testing.T) {
	var lines []string
	busy := int64(0)
	for i := 0; i <= 100; i++ {
		lines = append(lines, usageLine(float64(i)*2, busy, 100, usageJobA))
		if i < 3 {
			busy += 800
		} else {
			busy += 80
		}
	}
	u := trackUsage(t, lines...)[0]
	require.InDelta(t, 0.4, u.CPUP95, 0.05)
	require.InDelta(t, 4, u.CPUMax, 0.05)
}

func TestUsage_EachJobOnAVMIsSeparate(t *testing.T) {
	got := trackUsage(t,
		usageLine(0, 0, 100, usageJobA), usageLine(2, 800, 4000, usageJobA),
		usageLine(4, 800, 100, ""),
		usageLine(6, 800, 100, usageJobB), usageLine(8, 800, 200, usageJobB))
	require.Len(t, got, 2)
	require.Equal(t, "team/sub/firmware", got[1].Project)
	require.InDelta(t, 0, got[1].CPUAvg, 0.01)
	require.EqualValues(t, 200, got[1].MemoryPeakMB)
}

// Between the stages of a job, no container may be running for a moment.
func TestUsage_GapsDoNotSplitAJob(t *testing.T) {
	got := trackUsage(t,
		usageLine(0, 0, 100, usageJobA),
		usageLine(2, 200, 100, ""),
		usageLine(4, 400, 6000, "?"), // docker did not answer
		usageLine(6, 600, 100, usageJobA+" "))
	require.Len(t, got, 1)
	require.InDelta(t, 6, got[0].Seconds, 0.01)
	require.InDelta(t, 1, got[0].CPUAvg, 0.01)
	require.EqualValues(t, 6000, got[0].MemoryPeakMB, "a sample without an answer still belongs to the job")
	require.True(t, got[0].LowData)
}

func TestUsage_JobsSharingAVMAreNotMeasured(t *testing.T) {
	require.Empty(t, trackUsage(t, usageLine(0, 0, 100, usageJobA+" "+usageJobB), usageLine(2, 1, 100, usageJobA+" "+usageJobB)))
}

func TestUsage_CountersThatGoBackAreIgnored(t *testing.T) {
	u := trackUsage(t, usageLine(100, 9000, 100, usageJobA), usageLine(5, 10, 100, usageJobA), usageLine(7, 410, 100, usageJobA))[0]
	require.InDelta(t, 2, u.Seconds, 0.01)
	require.InDelta(t, 2, u.CPUAvg, 0.01)
}

func TestUsage_BadLines(t *testing.T) {
	for _, l := range []string{"", "Welcome to Debian", "1 2 3 4 5", "1 2 3 x 5 6"} {
		_, err := parseUsageSample(l)
		require.Error(t, err, l)
	}
}

// usageFixture has a VM whose sampler sends lines and then stays connected.
func usageFixture(t *testing.T, lines ...string) (*InstanceGroup, *createResult) {
	t.Helper()
	srv := newTestSSHServer(t, "pw")
	srv.set(strings.Join(lines, "\n")+"\n", 0, 0)
	srv.holdOpen = time.Minute
	g := hookGroup(t, srv)
	g.InstanceGroupName = t.Name()
	g.JobUsageFile = filepath.Join(t.TempDir(), "usage.jsonl")
	return g, &createResult{VAppHREF: "href", VAppName: "vapp", IPAddress: srv.host}
}

func usageRecords(t *testing.T, g *InstanceGroup) []jobUsage {
	t.Helper()
	data, err := os.ReadFile(g.JobUsageFile)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var got []jobUsage
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var u jobUsage
		require.NoError(t, json.Unmarshal([]byte(l), &u))
		got = append(got, u)
	}
	return got
}

var twoJobs = []string{
	usageLine(0, 0, 100, usageJobA), usageLine(2, 200, 4000, usageJobA), usageLine(4, 400, 100, usageJobA),
	usageLine(6, 600, 100, usageJobA), usageLine(8, 800, 100, usageJobA),
	usageLine(10, 800, 100, usageJobB),
}

func TestJobUsage_WritesARecordPerJobAndTheLastOneOnDelete(t *testing.T) {
	g, vm := usageFixture(t, twoJobs...)
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Eventually(t, func() bool { return len(usageRecords(t, g)) == 1 }, 5*time.Second, 10*time.Millisecond)
	g.stopJobUsage(vm.VAppHREF) // as a delete does
	got := usageRecords(t, g)
	require.Len(t, got, 2)
	require.Equal(t, "vapp", got[0].VM)
	require.Equal(t, t.Name(), got[0].InstanceGroup)
	require.Equal(t, 4, got[0].CPUs)
	require.EqualValues(t, 8000, got[0].MemoryMB)
	require.NotEmpty(t, got[0].Host)
	require.WithinDuration(t, time.Now(), got[0].FinishedAt, time.Minute)
	require.Equal(t, "8", got[1].JobID)
}

func TestJobUsage_OffByDefault(t *testing.T) {
	g, vm := usageFixture(t, twoJobs...)
	g.JobUsageFile = ""
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Empty(t, g.usage.running)
}

func usageMetric(t *testing.T, name, group, project string) *dto.Metric {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			if l[instanceGroupLabel] == group && l["project"] == project {
				return m
			}
		}
	}
	return nil
}

func TestJobUsage_Metrics(t *testing.T) {
	for name, perProject := range map[string]bool{"per project": true, "per group": false} {
		t.Run(name, func(t *testing.T) {
			g, vm := usageFixture(t, twoJobs...)
			g.JobUsageProjectMetrics = perProject
			g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
			require.Eventually(t, func() bool { return len(usageRecords(t, g)) == 1 }, 5*time.Second, 10*time.Millisecond)
			g.stopJobUsage(vm.VAppHREF)

			project, jobs := "", 2.0
			if perProject {
				project, jobs = "team/docs", 1
			}
			require.Equal(t, jobs, usageMetric(t, "fleeting_vcd_job_usage_jobs_total", t.Name(), project).GetCounter().GetValue())
			require.InDelta(t, 32, usageMetric(t, "fleeting_vcd_job_usage_cpu_allocated_seconds_total", t.Name(), project).GetCounter().GetValue(), 0.1)
			require.InDelta(t, 8, usageMetric(t, "fleeting_vcd_job_usage_cpu_used_seconds_total", t.Name(), project).GetCounter().GetValue(), 0.1)
			h := usageMetric(t, "fleeting_vcd_job_usage_memory_peak_ratio", t.Name(), project).GetHistogram()
			require.EqualValues(t, 1, h.GetSampleCount(), "a job with too few samples stays out of the histograms")
			require.InDelta(t, 0.5, h.GetSampleSum(), 0.01)
		})
	}
}

func TestConfig_JobUsageFileMustBeWritable(t *testing.T) {
	g := &InstanceGroup{JobUsageFile: filepath.Join(t.TempDir(), "missing", "usage.jsonl")}
	require.ErrorContains(t, g.populate(), "job_usage_file")
	g = &InstanceGroup{JobUsageFile: filepath.Join(t.TempDir(), "usage.jsonl")}
	require.NoError(t, g.populate())
}

// The sampler has to run in a plain sh and count CPU time as the kernel does.
func TestUsage_SamplerOutput(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the sampler reads Linux files")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-s")
	cmd.Stdin = strings.NewReader(usageSampler)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	var s [2]usageSample
	for i := range s {
		require.True(t, lines.Scan())
		s[i], err = parseUsageSample(lines.Text())
		require.NoError(t, err)
	}
	require.InDelta(t, 2, s[1].uptime-s[0].uptime, 1.5)
	require.Greater(t, s[1].cpu, s[0].cpu)
	require.LessOrEqual(t, float64(s[1].cpu-s[0].cpu)/1e6, 1.1*float64(runtime.NumCPU())*(s[1].uptime-s[0].uptime))
	require.Positive(t, s[0].memUsed)
	require.Greater(t, s[0].diskTotal, s[0].diskUsed)
}

// A job can control its VM, so what the VM sends is not trusted.
func TestUsage_RejectsImpossibleReadings(t *testing.T) {
	for _, l := range []string{
		"NaN 1 2 1 1 2", "Inf 1 2 1 1 2", "-1 1 2 1 1 2", // uptime
		"1 -1 2 1 1 2", "1 1 2 3 1 2", "1 1 2 -1 1 2", "1 1 2 1 -1 2", // counters, more memory free than there is
	} {
		_, err := parseUsageSample(l)
		require.Error(t, err, l)
	}
}

func TestUsage_IgnoresBadJobLabels(t *testing.T) {
	for _, l := range []string{"x|70|700|u", "7|x|700|u", "7|70|x|u", strings.Repeat("7", 30) + "|70|700|u", "7|70|700|" + strings.Repeat("u", 3000)} {
		s, err := parseUsageSample(usageLine(1, 1, 1, l))
		require.NoError(t, err)
		require.Empty(t, s.jobs, l)
	}
	for url, want := range map[string]string{
		"https://gitlab.example.com/team/sub.group/my_app-2/-/jobs/7":          "team/sub.group/my_app-2",
		"https://gitlab.example.com/team/{x=\"y\"}/-/jobs/7":                   "70",
		"https://gitlab.example.com/" + strings.Repeat("a", 300) + "/-/jobs/7": "70",
		"": "70",
	} {
		require.Equal(t, want, usageJob{id: "7", projectID: "70", url: url}.project())
	}
}

func TestUsage_CannotClaimMoreThanTheVMOrTheClock(t *testing.T) {
	var got []jobUsage
	tr := &usageTracker{size: vmSize{cpus: 4, memoryMB: 1000}, emit: func(u jobUsage) { got = append(got, u) }}
	for _, l := range []string{usageLine(0, 0, 7000, usageJobA), usageLine(2, 1e9, 7000, usageJobA), usageLine(1e9, 2e9, 7000, usageJobA)} {
		s, err := parseUsageSample(l)
		require.NoError(t, err)
		tr.add(s)
	}
	tr.finish()
	require.Len(t, got, 1)
	require.InDelta(t, 2, got[0].Seconds, 0.01, "uptime cannot run ahead of the clock")
	require.InDelta(t, 4, got[0].CPUMax, 0.01)
	require.EqualValues(t, 1000, got[0].MemoryPeakMB)
}

func TestJobUsage_LimitsRecordsPerVM(t *testing.T) {
	var lines []string
	for i := 1; i <= usageMaxJobsPerVM+50; i++ {
		lines = append(lines, usageLine(1, 1, 1, fmt.Sprintf("%d|70|700|", i)))
	}
	g, vm := usageFixture(t, lines...)
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Eventually(t, func() bool { return len(usageRecords(t, g)) >= usageMaxJobsPerVM }, 20*time.Second, 50*time.Millisecond)
	g.stopJobUsage(vm.VAppHREF)
	require.Len(t, usageRecords(t, g), usageMaxJobsPerVM)
}

func TestJobUsage_LimitsProjectLabels(t *testing.T) {
	g := &InstanceGroup{JobUsageProjectMetrics: true}
	for i := 0; i < usageMaxProjects; i++ {
		require.Equal(t, fmt.Sprint(i), g.usageProjectLabel(fmt.Sprint(i)))
	}
	require.Equal(t, "other", g.usageProjectLabel("new"))
	require.Equal(t, "0", g.usageProjectLabel("0"), "a known project keeps its label")
}

// A job can take over its VM's SSH server, and the address of a deleted VM can be
// reused, so the password is only sent once, before the VM is offered for jobs.
func TestJobUsage_LogsInOnceBeforeAnyJob(t *testing.T) {
	g, vm := usageFixture(t, twoJobs...)
	srv := &testSSHServer{host: vm.IPAddress, port: g.settings.ProtocolPort}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer proxy.Close()
	conns := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			conns <- c
			go forwardTo(c, srv)
		}
	}()
	g.settings.ProtocolPort = proxy.Addr().(*net.TCPAddr).Port

	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Len(t, conns, 1, "logged in before returning")
	require.Eventually(t, func() bool { return len(usageRecords(t, g)) == 1 }, 5*time.Second, 10*time.Millisecond)
	(<-conns).Close()
	require.Eventually(t, func() bool { return len(usageRecords(t, g)) == 2 }, 5*time.Second, 10*time.Millisecond, "what was measured is kept")
	require.True(t, usageRecords(t, g)[1].LowData, "the rest of the job was not seen")
	time.Sleep(1500 * time.Millisecond)
	require.Empty(t, conns, "no second login")
	start := time.Now()
	g.stopJobUsage(vm.VAppHREF)
	require.Less(t, time.Since(start), time.Second)
}

func TestJobUsage_UnreachableVMDoesNotHoldUpTheCreate(t *testing.T) {
	g, vm := usageFixture(t)
	l, err := net.Listen("tcp", "127.0.0.1:0") // accepts, but never answers
	require.NoError(t, err)
	defer l.Close()
	g.settings.ProtocolPort = l.Addr().(*net.TCPAddr).Port
	g.usage.loginTimeout = 200 * time.Millisecond
	start := time.Now()
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Less(t, time.Since(start), 2*time.Second)
	require.Empty(t, g.usage.running)
}

// A panic here would lose track of a VM that has already been created.
func TestJobUsage_RefusedSessionDoesNotFailTheCreate(t *testing.T) {
	for _, refuse := range []string{"session", "exec"} {
		t.Run(refuse, func(t *testing.T) {
			srv := newTestSSHServer(t, "pw")
			srv.refuse = refuse
			g := hookGroup(t, srv)
			g.JobUsageProjectMetrics = true
			require.NotPanics(t, func() {
				g.startJobUsage(&createResult{VAppHREF: "href", IPAddress: srv.host}, vmSize{cpus: 4, memoryMB: 8000})
			})
			require.Empty(t, g.usage.running)
		})
	}
}

// One VM must not use up the project labels of the whole group.
func TestJobUsage_LimitsProjectLabelsPerVM(t *testing.T) {
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, usageLine(1, 1, 1, fmt.Sprintf("%d|%d|700|", i, i)))
	}
	g, vm := usageFixture(t, lines...)
	g.JobUsageProjectMetrics = true
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Eventually(t, func() bool { return len(usageRecords(t, g)) >= 49 }, 5*time.Second, 10*time.Millisecond)
	g.stopJobUsage(vm.VAppHREF)
	require.Len(t, g.usage.projects, 20)
	require.Equal(t, 30.0, usageMetric(t, "fleeting_vcd_job_usage_jobs_total", t.Name(), "other").GetCounter().GetValue())
	require.Equal(t, "50", usageRecords(t, g)[49].Project, "the file keeps the project")
}

// Even part of a job is not measured once another job has shared the VM with it.
func TestUsage_OverlappingJobsAreNotMeasured(t *testing.T) {
	const jobC = "9|90|900|https://gitlab.example.com/team/c/-/jobs/9"
	both := usageJobA + " " + usageJobB
	got := trackUsage(t,
		usageLine(0, 0, 100, usageJobA), usageLine(2, 100, 100, usageJobA),
		usageLine(4, 900, 5000, both),
		usageLine(6, 1700, 100, usageJobA), usageLine(8, 1700, 100, usageJobB),
		usageLine(10, 1700, 100, jobC), usageLine(12, 1900, 100, jobC))
	require.Len(t, got, 1, "only the job that was alone")
	require.Equal(t, "9", got[0].JobID)
}

func TestJobUsage_ForgetsAVMThatDisappears(t *testing.T) {
	g, vm := usageFixture(t, twoJobs...)
	srv := newTestSSHServer(t, "pw") // ends the session right after its output
	srv.set(strings.Join(twoJobs, "\n")+"\n", 0, 0)
	g.settings.ProtocolPort = srv.port
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Eventually(t, func() bool {
		g.usage.mu.Lock()
		defer g.usage.mu.Unlock()
		return len(g.usage.running) == 0
	}, 5*time.Second, 10*time.Millisecond, "nothing else removes a VM deleted outside the plugin")
	require.Len(t, usageRecords(t, g), 2)
}

// Prometheus does not count the first value of a new series, so it has to see a
// zero before the first job ends.
func TestJobUsage_SeriesStartAtZero(t *testing.T) {
	for name, project := range map[string]string{"per project": "team/docs", "per group": ""} {
		t.Run(name, func(t *testing.T) {
			g, vm := usageFixture(t, usageLine(0, 0, 100, usageJobA))
			g.JobUsageProjectMetrics = project != ""
			g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
			defer g.stopJobUsage(vm.VAppHREF)
			for _, m := range []string{"jobs_total", "duration_seconds_total", "cpu_allocated_seconds_total", "cpu_used_seconds_total",
				"memory_allocated_byte_seconds_total", "memory_used_byte_seconds_total", "cpu_p95_ratio", "memory_peak_ratio"} {
				require.Eventually(t, func() bool {
					return usageMetric(t, "fleeting_vcd_job_usage_"+m, t.Name(), project) != nil
				}, 5*time.Second, 10*time.Millisecond, m)
			}
			require.Zero(t, usageMetric(t, "fleeting_vcd_job_usage_jobs_total", t.Name(), project).GetCounter().GetValue())
		})
	}
}

func TestJobUsage_Windows(t *testing.T) {
	srv := newTestSSHServer(t, "secret")
	srv.set(strings.ReplaceAll(strings.Join(twoJobs[:5], "\n"), "\n", "\r\n")+"\r\n", 0, 0)
	srv.holdOpen = time.Minute
	g := &InstanceGroup{log: testLogger(), JobUsageFile: filepath.Join(t.TempDir(), "usage.jsonl")}
	g.InstanceGroupName = t.Name()
	g.settings.OS = "windows"
	g.settings.Password = "secret"
	g.settings.ProtocolPort = srv.port
	vm := &createResult{VAppHREF: "href", VAppName: "vapp", IPAddress: srv.host}
	g.startJobUsage(vm, vmSize{cpus: 4, memoryMB: 8000})
	require.Eventually(t, func() bool { c, _ := srv.calls(); return len(c) == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // for the readings to arrive
	g.stopJobUsage(vm.VAppHREF)

	commands, stdins := srv.calls()
	require.Contains(t, commands[0], "GetSystemTimes", "PowerShell does not run a script on stdin reliably, so it is the command")
	require.Empty(t, stdins[0])
	got := usageRecords(t, g)
	require.Len(t, got, 1)
	require.Equal(t, "team/docs", got[0].Project)
	require.Equal(t, "https://gitlab.example.com/team/docs/-/jobs/7", got[0].JobURL)
}

// A Windows VM can be too busy after customization to start a session quickly.
func TestJobUsage_WindowsGetsLongerToAnswer(t *testing.T) {
	g := &InstanceGroup{}
	require.Equal(t, 10*time.Second, g.usageLoginLimit())
	g.settings.OS = "windows"
	require.Equal(t, 2*time.Minute, g.usageLoginLimit())
	g.usage.loginTimeout = time.Second
	require.Equal(t, time.Second, g.usageLoginLimit())
}
