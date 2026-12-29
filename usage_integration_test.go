package vcd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usageJobScript runs a container labelled like a CI job for 40 seconds. It keeps
// one CPU busy and holds 1 GB of memory. The image is empty and borrows the VM's
// own programs, so no registry is needed. Prints the memory (KB) in use before.
const usageJobScript = `set -e
r=$(mktemp -d); mkdir $r/usr; for l in bin lib lib64; do ln -s usr/$l $r/$l; done
tar -C $r -c . | docker import - usage-test >/dev/null
while read -r k v _; do case $k in MemTotal:) t=$v;; MemAvailable:) a=$v;; esac; done </proc/meminfo
p=com.gitlab.gitlab-runner
docker run --rm --network none --shm-size 2g -v /usr:/usr:ro \
  -l $p.job.id=7 -l $p.project.id=70 -l $p.pipeline.id=700 \
  -l $p.job.url=https://gitlab.example.com/team/docs/-/jobs/7 usage-test \
  /bin/sh -c 'dd if=/dev/zero of=/dev/shm/x bs=1M count=1024 2>/dev/null; timeout 40 sh -c "while :; do :; done" || true'
echo $((t-a))`

// TestInstanceGroup_JobUsage verifies a job's usage is measured on a real VM and
// survives the VM being deleted as soon as the job ends.
func TestInstanceGroup_JobUsage(t *testing.T) {
	skipIfNoVCDEnv(t)

	file := filepath.Join(t.TempDir(), "usage.jsonl")
	raw, ig := newTestInstanceGroupWith(t, func(g *InstanceGroup) {
		g.JobUsageFile = file
		g.JobUsageProjectMetrics = true
	})
	ctx, cancel := context.WithTimeout(context.Background(), igTestTimeout)
	defer cancel()

	ig.Increase(1)
	vm := waitForPhase(t, ctx, ig, PhaseRunning, 1)[0]

	cost, err := raw.runRemoteScript(ctx, vm.IPAddress, `b() { t=0; for g in /sys/fs/cgroup/*/cpu.stat; do read -r _ n <$g; t=$((t+n)); done; echo $t; }
x=$(b); sleep 20; y=$(b); echo "$(((y-x)/1000)) ms of CPU time in 20s"`, nil)
	require.NoError(t, err)
	t.Logf("idle VM with the sampler running: %s", cost)

	before, err := raw.runRemoteScript(ctx, vm.IPAddress, usageJobScript, nil)
	require.NoError(t, err, before)
	ig.Decrease([]string{vm.ID})
	waitForNonDeletedCount(t, ctx, ig, 0)

	data, err := os.ReadFile(file)
	require.NoError(t, err)
	t.Logf("memory in use before the job (KB): %s", before)
	t.Logf("record: %s", data)
	records := usageRecords(t, raw)
	require.Len(t, records, 1)
	u := records[0]
	assert.Equal(t, "team/docs", u.Project)
	assert.Equal(t, vm.Name, u.VM)
	assert.InDelta(t, 40, u.Seconds, 5)
	assert.InDelta(t, 1, u.CPUAvg, 0.2)
	assert.InDelta(t, 1, u.CPUP95, 0.25)
	assert.Greater(t, u.MemoryPeakMB, int64(1024))
	assert.Less(t, u.MemoryPeakMB, int64(2048))
	assert.False(t, u.LowData)
	assert.NotNil(t, usageMetric(t, "fleeting_vcd_job_usage_memory_peak_ratio", raw.InstanceGroupName, "team/docs"))
}

// windowsUsageJobScript runs a container labelled like a CI job that keeps one CPU
// busy for 40 seconds, while the script itself holds 1 GB of memory: Windows
// containers share the VM's memory, and this image has no program to use it. The
// image has to match the VM's Windows version. Docker may not have started by
// itself after customization.
const windowsUsageJobScript = `Start-Service docker
$image = 'hello-world:nanoserver-' + @{ '20348' = 'ltsc2022'; '26100' = 'ltsc2025' }[[string][Environment]::OSVersion.Version.Build]
docker pull -q $image | Out-Null
$p = 'com.gitlab.gitlab-runner'
$os = Get-CimInstance Win32_OperatingSystem
$a = New-Object byte[] 1GB
for ($i = 0; $i -lt 1GB; $i += 4096) { $a[$i] = 1 }
$id = docker run -d --network none -l "$p.job.id=7" -l "$p.project.id=70" -l "$p.pipeline.id=700" -l "$p.job.url=https://gitlab.example.com/team/docs/-/jobs/7" $image cmd /c 'for /l %i in (1,0,2) do @rem'
Start-Sleep 40
docker rm -f $id | Out-Null
$os.TotalVisibleMemorySize - $os.FreePhysicalMemory`

// windowsBusyScript prints how many CPUs were busy over 30 seconds, then the
// processes that used the most CPU time in it.
const windowsBusyScript = `$cpus = [Environment]::ProcessorCount
function idle {
  $c = @(Get-CimInstance Win32_PerfRawData_PerfOS_Processor -Filter "Name<>'_Total'")
  [pscustomobject]@{ idle = ($c | Measure-Object PercentProcessorTime -Sum).Sum; at = $c[0].Timestamp_Sys100NS }
}
$old = @{}; Get-Process | ForEach-Object { $old[$_.Id] = $_.CPU }
$a = idle; Start-Sleep 30; $b = idle
$busy = $cpus - ($b.idle - $a.idle) / ($b.at - $a.at)
$top = Get-Process | Where-Object { $_.Id -ne 0 } | ForEach-Object { [pscustomobject]@{ n = $_.ProcessName; c = ($_.CPU - $old[$_.Id]) / 30 } } | Sort-Object c -Descending | Select-Object -First 4
$inv = [Globalization.CultureInfo]::InvariantCulture
$busy.ToString('0.00', $inv) + ' ' + (($top | ForEach-Object { $_.n + '=' + $_.c.ToString('0.00', $inv) }) -join ' ')`

// waitForCalmWindows waits until Windows has used little CPU in two checks in a
// row. A fresh VM may still be installing updates, and job usage counts the whole VM.
func waitForCalmWindows(t *testing.T, ctx context.Context, g *InstanceGroup, addr string) {
	t.Helper()
	start := time.Now()
	for calm := 0; calm < 2; {
		require.Less(t, time.Since(start), 45*time.Minute, "Windows never calmed down")
		out, err := g.runRemoteScript(ctx, addr, windowsBusyScript, nil)
		require.NoError(t, err, out)
		t.Logf("CPUs busy without a job, %s after ready: %s", time.Since(start).Round(time.Second), out)
		busy, err := strconv.ParseFloat(strings.Fields(out)[0], 64)
		require.NoError(t, err)
		require.GreaterOrEqual(t, busy, -0.1, "the CPU reading is wrong")
		if calm++; busy > 0.25 {
			calm = 0
			time.Sleep(30 * time.Second)
		}
	}
}

// TestWindowsInstanceGroup_JobUsage is TestInstanceGroup_JobUsage for a Windows
// template that has Docker.
func TestWindowsInstanceGroup_JobUsage(t *testing.T) {
	skipIfNoWindowsEnv(t)

	file := filepath.Join(t.TempDir(), "usage.jsonl")
	raw, ig := newTestInstanceGroupWith(t, windowsTestGroup, func(g *InstanceGroup) {
		g.JobUsageFile = file
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	ig.Increase(1)
	vm := waitForPhase(t, ctx, ig, PhaseRunning, 1)[0]
	waitForCalmWindows(t, ctx, raw, vm.IPAddress)
	before, err := raw.runRemoteScript(ctx, vm.IPAddress, windowsUsageJobScript, nil)
	require.NoError(t, err, before)
	ig.Decrease([]string{vm.ID})
	waitForNonDeletedCount(t, ctx, ig, 0)

	t.Logf("memory in use before the job (KB): %s", before)
	checkWindowsJobUsage(t, raw, before)
}

func checkWindowsJobUsage(t *testing.T, g *InstanceGroup, before string) {
	t.Helper()
	usedBefore, err := strconv.ParseFloat(strings.TrimSpace(before), 64) // KB
	require.NoError(t, err)
	data, err := os.ReadFile(g.JobUsageFile)
	require.NoError(t, err)
	t.Logf("record: %s", data)
	records := usageRecords(t, g)
	require.Len(t, records, 1)
	u := records[0]
	assert.Equal(t, "team/docs", u.Project)
	assert.InDelta(t, 40, u.Seconds, 10) // starting and removing a Windows container is slow
	assert.InDelta(t, 1, u.CPUAvg, 0.35) // Windows itself is busier than Linux
	assert.InDelta(t, usedBefore/1024+1024, float64(u.MemoryPeakMB), 400)
	assert.False(t, u.LowData)
}
