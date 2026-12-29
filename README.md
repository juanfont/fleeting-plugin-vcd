# fleeting-plugin-vcd

A GitLab [Fleeting](https://docs.gitlab.com/runner/fleet_scaling/fleeting.html) plugin for [VMware Cloud Director](https://www.vmware.com/products/cloud-infrastructure/cloud-director).

## Overview

This plugin enables GitLab Runner to dynamically provision and manage virtual machines in VMware Cloud Director for CI/CD job execution. It's part of GitLab's Fleeting ecosystem, which replaces Docker Machine for autoscaling runners.

Fleeting is an abstraction layer for cloud providers' instance groups, allowing for the provisioning of multiple identical instances with a minimal API focused on creation, connection, and deletion.

## Features

- Dynamic provisioning of VMs in VMware Cloud Director
- Support for both Linux and Windows VMs
- SSH key and password-based authentication
- Customizable VM resources (CPU, memory, disk size)
- A shared limit on vCD operations, with automatic back-off when the organization's simultaneous-operation limit is hit
- Clean restarts: VMs left by a previous run are deleted before new ones are created
- A deadline on every VM create, so a stuck create never holds a slot forever
- Lifecycle hooks: scripts run on each VM before it takes jobs and before it is deleted (Linux)
- Automatic garbage collection of stuck/failed instances
- Debug HTTP server with a live status page, a JSON endpoint and Prometheus metrics

## Requirements

- VMware Cloud Director 10.4+ (for API token authentication)
- GitLab Runner with Fleeting support
- VM template with VMware Tools installed

## Installation

Download the latest release from [GitHub Releases](https://github.com/juanfont/fleeting-plugin-vcd/releases) and place the binary in a location accessible by GitLab Runner.

## Assumptions

- The vApp template must have a single VM
- The OS template must have VMware Tools (or open-vm-tools for Linux) installed
- If using the Docker Autoscaler executor, the Docker daemon must be installed and running on the VM
- For Windows machines, the OpenSSH service must be enabled with PowerShell as its default shell (WinRM is not supported)
- The plugin owns every vApp whose name starts with `vapp_name_prefix` and carries its `instance_group_name` metadata: on startup it deletes those it did not create. Never share an `instance_group_name` between runners

### Windows readiness

Windows guest customization can reboot a VM after SSH first answers. A Windows VM is therefore only reported ready once its SSH port has answered 15 checks in a row, 20 seconds apart (the count restarts on any drop, giving up after 50 checks), and a login with the configured password works. Expect a Windows VM to take about 10 minutes from create to ready, occasionally up to about 17; consider `create_timeout = "30m"` for Windows runners. Some templates refuse the password for longer and then reboot, which was measured at 19 minutes from power-on: the plugin keeps trying until `create_timeout`, so use `"40m"` for those. [docs/windows-readiness.md](docs/windows-readiness.md) explains why the plugin waits and where the numbers come from.

## Configuration

The plugin is configured via the GitLab Runner's `config.toml` file under `[runners.autoscaler.plugin_config]`.

### Required Configuration

| Parameter | Description |
|-----------|-------------|
| `name` | Unique name for this runner instance |
| `url` | VMware Cloud Director API URL |
| `org` | VCD Organization name |
| `token` | API token for authentication (VCD 10.4+) |
| `virtual_datacenter` | Virtual Datacenter name |
| `network` | Network to attach VMs to |
| `ip_allocation_mode` | IP allocation mode: `POOL` or `DHCP` |
| `instance_group_name` | Metadata tag to identify VMs belonging to this group |
| `vapp_name_prefix` | Prefix for vApp names |
| `catalog` | VCD Catalog containing the VM template |
| `template` | Template name within the catalog |
| `storage_profile` | Storage profile for VM disks |
| `sizing_policy` | Name of a vCD VM sizing policy that sets CPU and memory. Replaces the next three options |
| `cpu_count` | Number of vCPUs. Required without `sizing_policy` |
| `cores_per_socket` | CPU cores per socket. Required without `sizing_policy` |
| `memory_mb` | Memory in MB. Required without `sizing_policy` |

### Optional Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `disk_size_gb` | Disk size in GB (0 = use template default) | `0` |
| `nested_virtualization` | Expose hardware-assisted CPU virtualization to the VM, so it can run its own VMs (KVM, Hyper-V, WSL2). `false` leaves the template's setting unchanged | `false` |
| `debug_server_addr` | Debug HTTP server address (e.g., `127.0.0.1:27060`). Serves a live status page at `/`, the same data as JSON at `/api/status`, and Prometheus metrics at `/metrics` | disabled |
| `max_concurrent_creates` | Maximum number of VMs being created simultaneously | `3` |
| `max_concurrent_deletes` | Maximum number of VMs being deleted simultaneously | `5` |
| `max_concurrent_operations` | Maximum vCD operations (creates and deletes together, including restart cleanup) in flight. One slot is kept for creates when the value is 2 or more. Keep the sum across runners sharing a vCD organization below its simultaneous-operation limit | `4` |
| `create_timeout` | Longest a single VM create may take (Go duration) before it is abandoned, its vApp cleaned up and the create retried | `"20m"` |
| `startup_cleanup_timeout` | After a start, VMs left by the previous run are deleted before any new VM is created. This is the longest creates wait for that cleanup (Go duration) | `"30m"` |
| `before_ready_script` | Script run on each new VM over SSH (`sh -s` on Linux, PowerShell on Windows) before it is offered for jobs. If it fails, the VM is deleted and the create retried. `FLEETING_HOOK`, `FLEETING_INSTANCE_GROUP`, `FLEETING_VAPP_NAME`, `FLEETING_VM_NAME` and `FLEETING_IP` are set | disabled |
| `before_ready_timeout` | Longest `before_ready_script` may run (Go duration) | `"5m"` |
| `before_delete_script` | Script run on each VM over SSH (`sh -s` on Linux, PowerShell on Windows) before it is deleted, including VMs left from a previous run. Best effort: a failure is logged and the VM is deleted anyway. At shutdown, scripts for all VMs run in parallel before the deletes | disabled |
| `before_delete_timeout` | Longest `before_delete_script` may run, including looking up the VM's address (Go duration) | `"2m"` |
| `job_usage_file` | File on the runner host that gets one JSON line per CI job with the CPU, memory and disk it really used (Docker Autoscaler executor) | disabled |
| `job_usage_project_metrics` | Break the `fleeting_vcd_job_usage_*` metrics down by GitLab project. Anyone who can read the metrics then sees project names | `false` |
| `session_refresh_interval` | Renew the shared VCD session before API work after this interval; positive Go duration below 24h | `"20h"` |

### Example Configuration

See [`config.example.toml`](config.example.toml) for a complete example configuration.

```toml
[[runners]]
executor = "docker-autoscaler"

[runners.autoscaler]
plugin = "fleeting-plugin-vcd"
capacity_per_instance = 1
max_instances = 5

[runners.autoscaler.plugin_config]
name = "my-runner"
url = "https://vcd.example.com/api"
org = "MyOrg"
token = "your-api-token"
virtual_datacenter = "MyVDC"
network = "MyNetwork"
ip_allocation_mode = "POOL"
instance_group_name = "gitlab-runners"
vapp_name_prefix = "gitlab-runner"
catalog = "MyCatalog"
template = "Ubuntu-22.04"
storage_profile = "MyStorageProfile"
cpu_count = 4
cores_per_socket = 2
memory_mb = 8192
disk_size_gb = 100

# Optional: Enable debug server
debug_server_addr = "127.0.0.1:27060"

[runners.autoscaler.connector_config]
use_static_credentials = true
username = "root"
password = "your-password"
```

## How It Behaves

### Operation limit and throttling

Every create and delete (including restart cleanup) takes a slot from `max_concurrent_operations` for its whole run; one slot is kept for creates. When vCD answers "the maximum number of simultaneous operations for organization" has been reached, the plugin pauses all new work for the group with an exponential backoff (15s, doubling to 5m, with jitter), replays the rejected call once the pause ends, and resets the backoff after the next operation completes. Throttling never trips the create circuit breaker.

### Restarts

Set the VM size either with `cpu_count`, `cores_per_socket` and `memory_mb`, or with `sizing_policy`, the name of a VM sizing policy assigned to your virtual datacenter. Setting both is an error. A VM that does not end up with the requested size is discarded instead of being offered for jobs.

The plugin remembers the template, network, storage profile and compute policy it looks up in vCD for 30 minutes, so later VMs start sooner. After you replace a template under the same name, new VMs can use the old one for up to that long if it still exists in vCD; restart the runner to use the new one at once. A failed create also clears what was remembered.

On startup the plugin lists the group's vApps. Any it did not create in this run are leftovers from a previous run: they are deleted first, and no new VM is created until they are gone (or `startup_cleanup_timeout` passes). This frees storage and operation slots before the pool is rebuilt. Progress is logged every minute (`startup cleanup in progress ... leftovers_remaining=...`) and exposed as `fleeting_vcd_startup_hold` and `fleeting_vcd_startup_leftovers_remaining`. A vApp that vCD has failed to delete 3 times no longer holds new VMs: it is still retried in the background and counted in `fleeting_vcd_stuck_deletes`, which is worth an alert because it may need a vCD administrator.

### Job usage

Set `job_usage_file`, `job_usage_project_metrics` or both to find jobs that run on VMs larger than they need. While a VM runs, the plugin keeps one extra SSH session open to it and reads CPU, memory and disk use (on Windows, of the system drive) every 2 seconds, together with the labels GitLab Runner puts on job containers. Nothing is installed on the VM, the lifecycle hooks stay free, and the numbers are kept by the plugin, so they survive the VM. Collecting never fails a create, a job or a delete; a VM that does not answer delays its own create by at most 10 seconds (2 minutes on Windows).

- Each line of the file has the job, project and pipeline IDs, the job URL, the VM size, average, 95th percentile and highest CPU use, average and peak memory, and peak disk use. The file is not rotated by the plugin; `logrotate` can move it at any time.
- The metrics hold the CPU and memory jobs had available and used, plus histograms of peak memory and 95th percentile CPU as a share of the VM. Import [`grafana-job-usage.json`](grafana-job-usage.json) for a table of projects.
- The numbers are for the whole VM, so they include the operating system and Docker, and need `capacity_per_instance = 1`. A job that shares its VM with another one, even briefly, is not measured.
- On Windows, CPU use can read too high for jobs that start soon after the VM is ready: Windows may still be installing updates or running security scans. Use a template with its updates finished to avoid this.
- On Windows, a PowerShell process of about 100 MB stays running on the VM for this. Hyper-V isolated containers are not measured correctly, because their CPU time is not visible to the VM; process isolation, the default on Windows Server, is.
- A job with root on its VM can fake readings, also in the name of another project, so treat the numbers as a guide, not as proof. Impossible values are dropped, and at most 2000 projects (20 per VM) get their own label; the rest are counted as `other`.
- To collect job usage the plugin logs in once, before the VM gets jobs, and never reconnects, so this does not send the password to a VM that has run a job. `before_delete_script`, if you use it, still logs in after jobs have run. If that connection drops, the rest of that VM's jobs is not measured.
- Jobs with fewer than 5 readings, or cut short by a lost connection, are marked `low_data` and left out of the histograms. A job running when the plugin restarts is recorded only up to then.

### Lifecycle hooks

`before_ready_script` runs on each new VM over SSH after it is reachable and before it is offered for jobs; if it fails or times out, the VM is deleted and the create retried. `before_delete_script` runs before a VM is deleted, including leftovers from a previous run; it is best effort, bounded by `before_delete_timeout`, runs at most once per VM, and never blocks the delete. On Linux, scripts are fed to `sh -s` with `FLEETING_*` variables set. See [`config.example.toml`](config.example.toml) for one-line and multi-line examples, and note that `sh` reports only the last command's status, so start multi-line scripts with `set -e`.

On Windows, scripts are PowerShell (5.1 or later). The plugin sends a small bootstrap as the SSH command and the script on stdin, then runs the script one statement at a time and stops at the first failure: a failing cmdlet exits 1, a native command's non-zero exit code is returned as is, a parse error exits 2 before anything runs, and `exit N` keeps N. The `FLEETING_*` values are available as `$env:FLEETING_...`. Check `$LASTEXITCODE` yourself if a native command's non-zero exit is expected and harmless.

Results are exposed as `fleeting_vcd_hook_runs_total{hook,result}` and `fleeting_vcd_hook_duration_seconds`.

## Debug Server

When `debug_server_addr` is configured, the plugin serves:

- `/` — a live status page: instance counts by phase, startup cleanup progress, operations in flight, throttle pause, circuit breaker, reconcile loop health, and a filterable instance table. It refreshes in place (2s/5s/15s or paused) and pauses while the tab is hidden.
- `/api/status` — the same data as JSON, for scripts and monitoring.
- `/metrics` — Prometheus metrics. `fleeting_vcd_last_reconcile_timestamp_seconds` is worth alerting on: it stops advancing if the reconcile loop stalls.

## Building from Source

```bash
# Using goreleaser
goreleaser build --single-target --snapshot --clean

# Or using make
make build
```

## Running Tests

Unit tests need no vCD access:

```bash
go test -count=1 -race -skip 'TestBasicCloudDirector|TestProvisioning' .
```

(`make test` runs everything, including the integration tests below, and fails without the `VCD_*` variables.)

## Running Integration Tests

Integration tests create and delete real VMs. They require environment variables (not used by the plugin itself, only for tests):

```bash
export VCD_URL="https://vcd.example.com/api"
export VCD_ORG="MyOrg"
export VCD_TOKEN="your-api-token"
export VCD_VDC="MyVDC"
export VCD_NETWORK="MyNetwork"
export VCD_NETWORK_ALLOCATION_MODE="POOL"
export VCD_CATALOG="MyCatalog"
export VCD_TEMPLATE="Ubuntu-22.04"
export VCD_VAPP_NAME_PREFIX="test-runner"
export VCD_STORAGE_PROFILE="MyStorageProfile"
export VCD_CPU_COUNT="2"
export VCD_CORES_PER_SOCKET="2"
export VCD_MEMORY_MB="4096"
export VCD_DISK_SIZE_GB="50"

go test -count=1 -run 'TestInstanceGroup_' -timeout 180m -v .
```

The Linux `TestInstanceGroup_` suite takes about two hours. Windows tests run separately against a Windows template (about an hour):

```bash
VCD_WINDOWS_TEMPLATE="Windows-11" go test -count=1 -run 'TestWindowsInstanceGroup_' -timeout 240m -v .
```

Each test uses its own random instance group, so it never touches VMs of real runners. Run a single test with `-run 'TestInstanceGroup_CreateSingle$'`.

To exercise session renewal during real create/delete task polling with the same
test environment, run:

```bash
go test -run '^TestInstanceGroup_SessionRenewal$' -timeout 2h -count=1
```

This test creates and deletes one VM, uses a 30-second renewal interval, and sends
an invalid bearer on one task read during each operation to trigger a real 401.
It does not revoke the API token. Production validation still requires observing
a runner for more than 48 hours with the default 20-hour renewal interval.

## History

This plugin is based on:

- My previous [Docker Machine driver for VCD](https://github.com/juanfont/docker-machine-driver-vcd)
- The [Hetzner](https://gitlab.com/hetznercloud/fleeting-plugin-hetzner) plugin for Fleeting
- Joe Burnett's [Fleeting explanation on YouTube](https://www.youtube.com/watch?v=niZ508K4dts)

## Contributing

Contributions are welcome! Please feel free to submit a Pull Request.

## License

See [LICENSE](LICENSE) file.
