package vcd

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// All metrics include "instance_group" label to differentiate between multiple runners
const instanceGroupLabel = "instance_group"

var (
	// Instance Lifecycle Metrics
	InstancesCreatedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_instances_created_total",
		Help: "Total number of instances created",
	}, []string{instanceGroupLabel})

	InstancesDeletedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_instances_deleted_total",
		Help: "Total number of instances deleted",
	}, []string{instanceGroupLabel})

	InstancesFailedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_instances_failed_total",
		Help: "Total number of failed instance operations",
	}, []string{instanceGroupLabel, "operation"})

	InstancesCurrentByState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_instances_current",
		Help: "Current number of instances by state",
	}, []string{instanceGroupLabel, "state"})

	InstanceCreationDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_instance_creation_duration_seconds",
		Help:    "Time taken to create an instance",
		Buckets: []float64{30, 60, 90, 120, 180, 300, 600, 900, 1200}, // 30s to 20min
	}, []string{instanceGroupLabel})

	InstanceDeletionDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_instance_deletion_duration_seconds",
		Help:    "Time taken to delete an instance",
		Buckets: []float64{10, 30, 60, 120, 300, 600, 1200, 1800, 3600}, // 10s to 60min
	}, []string{instanceGroupLabel})

	// Garbage Collection Metrics
	GCRunsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_gc_runs_total",
		Help: "Total number of garbage collection runs",
	}, []string{instanceGroupLabel})

	GCInstancesCollectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_gc_instances_collected_total",
		Help: "Total number of instances cleaned up by garbage collection",
	}, []string{instanceGroupLabel})

	GCDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_gc_duration_seconds",
		Help:    "Time taken to run garbage collection",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300},
	}, []string{instanceGroupLabel})

	// VCD API Metrics
	APICallsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_api_calls_total",
		Help: "Total number of VCD API calls",
	}, []string{instanceGroupLabel, "operation"})

	APIErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_api_errors_total",
		Help: "Total number of VCD API errors",
	}, []string{instanceGroupLabel, "operation"})

	ThrottleEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_throttle_events_total",
		Help: "Total number of requests rejected by the vCD organization operation limit",
	}, []string{instanceGroupLabel})

	ThrottlePauseSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_throttle_pause_seconds",
		Help: "Length of the pause in effect because of the vCD organization operation limit; 0 once dispatch resumes",
	}, []string{instanceGroupLabel})

	APIDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_api_duration_seconds",
		Help:    "Time taken for VCD API calls",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600}, // 0.1s to 60min
	}, []string{instanceGroupLabel, "operation"})

	// Pool Status Metrics
	PoolSize = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_pool_size",
		Help: "Current pool size",
	}, []string{instanceGroupLabel})

	PoolMaxSize = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_pool_max_size",
		Help: "Configured maximum pool size",
	}, []string{instanceGroupLabel})

	// State Manager Metrics (now backed by desiredStateStore)
	StateManagerInstancesTotal = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_state_manager_instances_total",
		Help: "Total instances tracked in state store",
	}, []string{instanceGroupLabel})

	StateManagerInstancesByState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_state_manager_instances_by_state",
		Help: "Instances by fleeting state in state store",
	}, []string{instanceGroupLabel, "state"})

	// Reconciler Metrics
	ReconcileDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_reconcile_duration_seconds",
		Help:    "Time taken for a single reconciliation cycle",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600}, // 0.1s to 60min
	}, []string{instanceGroupLabel})

	ReconcileTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_reconcile_total",
		Help: "Total number of reconciliation cycles",
	}, []string{instanceGroupLabel})

	LastReconcileTimestamp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_last_reconcile_timestamp_seconds",
		Help: "Unix time the last reconciliation cycle finished; alert when it stops advancing",
	}, []string{instanceGroupLabel})

	StartupHold = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_startup_hold",
		Help: "1 while creates are held for startup cleanup of the previous run's vApps, else 0",
	}, []string{instanceGroupLabel})

	StartupLeftoversRemaining = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_startup_leftovers_remaining",
		Help: "Leftover vApps from the previous run not yet deleted during startup cleanup, without stuck ones",
	}, []string{instanceGroupLabel})

	StuckDeletes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleeting_vcd_stuck_deletes",
		Help: "vApps vCD has failed to delete at least 3 times; still retried, but may need a vCD administrator",
	}, []string{instanceGroupLabel})

	LeftoverVAppsQueuedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_leftover_vapps_queued_total",
		Help: "Total number of vApps not owned by this process that were queued for deletion",
	}, []string{instanceGroupLabel})

	HookRunsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_hook_runs_total",
		Help: "Lifecycle hook script runs by hook and result (ok, failed, skipped)",
	}, []string{instanceGroupLabel, "hook", "result"})

	HookDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_hook_duration_seconds",
		Help:    "Time taken by lifecycle hook scripts",
		Buckets: []float64{0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600},
	}, []string{instanceGroupLabel, "hook"})

	// Job usage. The project label is empty unless job_usage_project_metrics is set.
	JobUsageJobsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_jobs_total",
		Help: "CI jobs whose resource usage was measured",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageDurationTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_duration_seconds_total",
		Help: "Time CI jobs ran",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageCPUAllocatedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_cpu_allocated_seconds_total",
		Help: "CPU time CI jobs had available: the VM's CPUs times the job's duration",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageCPUUsedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_cpu_used_seconds_total",
		Help: "CPU time used on the VM while CI jobs ran",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageMemoryAllocatedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_memory_allocated_byte_seconds_total",
		Help: "Memory CI jobs had available times their duration",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageMemoryUsedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fleeting_vcd_job_usage_memory_used_byte_seconds_total",
		Help: "Memory used on the VM while CI jobs ran times their duration",
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageCPUP95Ratio = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_job_usage_cpu_p95_ratio",
		Help:    "Share of the VM's CPUs a CI job stayed below for 95% of its time",
		Buckets: jobUsageRatioBuckets,
	}, []string{instanceGroupLabel, projectLabel})

	JobUsageMemoryPeakRatio = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fleeting_vcd_job_usage_memory_peak_ratio",
		Help:    "Highest share of the VM's memory in use while a CI job ran",
		Buckets: jobUsageRatioBuckets,
	}, []string{instanceGroupLabel, projectLabel})
)

const projectLabel = "project"

// Few buckets: every project has its own histogram.
var jobUsageRatioBuckets = []float64{0.1, 0.25, 0.5, 0.75, 0.9}
