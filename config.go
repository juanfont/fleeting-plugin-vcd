package vcd

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func (g *InstanceGroup) validate() error {
	errs := []error{}

	// Defaults
	if g.settings.Protocol == "" {
		g.settings.Protocol = provider.ProtocolSSH
	}

	// Checks
	if g.Name == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: name"))
	}

	if g.StrURL == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: url"))
	}

	_, err := url.Parse(g.StrURL)
	if err != nil {
		errs = append(errs, fmt.Errorf("invalid url: %s", err))
	}

	if g.Org == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: org"))
	}

	if g.Token == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: token"))
	}

	if g.VirtualDatacenter == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: virtual_datacenter"))
	}

	if g.Network == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: network"))
	}

	if g.IPAllocationMode == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: ip_allocation_mode"))
	}

	if g.IPAllocationMode != "DHCP" && g.IPAllocationMode != "POOL" {
		errs = append(errs, fmt.Errorf("invalid ip_allocation_mode: %s", g.IPAllocationMode))
	}

	if g.InstanceGroupName == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: instance_group_name"))
	}

	if g.VAppNamePrefix == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: vapp_name_prefix"))
	}

	if g.Catalog == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: catalog"))
	}

	if g.Template == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: template"))
	}

	if g.StorageProfile == "" {
		errs = append(errs, fmt.Errorf("missing required plugin config: storage_profile"))
	}

	// A sizing policy sets CPU and memory, so a size next to it would be ignored
	// or contradict it.
	if g.SizingPolicy != "" {
		if g.CPUCount != 0 || g.CoresPerSocket != 0 || g.MemoryMB != 0 {
			errs = append(errs, fmt.Errorf("sizing_policy cannot be combined with cpu_count, cores_per_socket or memory_mb: the policy sets them"))
		}
	} else {
		if g.CPUCount == 0 {
			errs = append(errs, fmt.Errorf("missing required plugin config: cpu_count"))
		}

		if g.CoresPerSocket == 0 {
			errs = append(errs, fmt.Errorf("missing required plugin config: cores_per_socket"))
		}

		if g.MemoryMB == 0 {
			errs = append(errs, fmt.Errorf("missing required plugin config: memory_mb"))
		}
	}

	// Disk size is optional
	// if g.DiskSizeGB == 0 {
	// 	errs = append(errs, fmt.Errorf("missing required plugin config: disk_size_gb"))
	// }

	if g.settings.UseStaticCredentials {
		if g.settings.Password == "" && g.settings.Key == nil {
			// we don't check Username because with vcd/vmware-tools we have to use either root or Administrator
			return fmt.Errorf("either root/password password or ssh key are required when using static credentials")
		}
	}

	return errors.Join(errs...)
}

func (g *InstanceGroup) populate() error {
	g.sessionRefreshInterval = defaultSessionRefreshInterval
	if g.SessionRefreshInterval != "" {
		interval, err := time.ParseDuration(g.SessionRefreshInterval)
		if err != nil || interval <= 0 || interval >= 24*time.Hour {
			return fmt.Errorf("session_refresh_interval must be a positive duration below 24h")
		}
		g.sessionRefreshInterval = interval
	}

	g.createTimeout = defaultCreateTimeout
	if g.CreateTimeout != "" {
		d, err := time.ParseDuration(g.CreateTimeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("create_timeout must be a positive duration")
		}
		g.createTimeout = d
	}

	g.startupCleanupTimeout = defaultStartupCleanupTimeout
	if g.StartupCleanupTimeout != "" {
		d, err := time.ParseDuration(g.StartupCleanupTimeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("startup_cleanup_timeout must be a positive duration")
		}
		g.startupCleanupTimeout = d
	}

	var err error
	if g.beforeReadyTimeout, err = parsePositiveDuration("before_ready_timeout", g.BeforeReadyTimeout, defaultBeforeReadyTimeout); err != nil {
		return err
	}
	if g.beforeDeleteTimeout, err = parsePositiveDuration("before_delete_timeout", g.BeforeDeleteTimeout, defaultBeforeDeleteTimeout); err != nil {
		return err
	}

	if g.JobUsageFile != "" {
		f, err := openJobUsageFile(g.JobUsageFile)
		if err != nil {
			return fmt.Errorf("job_usage_file: %w", err)
		}
		f.Close()
	}

	parsedURL, err := url.Parse(g.StrURL)
	if err != nil {
		return fmt.Errorf("invalid url: %s", err)
	}

	g.parsedURL = parsedURL

	if g.MaxConcurrentCreates <= 0 {
		g.MaxConcurrentCreates = defaultMaxConcurrentCreates
	}
	if g.MaxConcurrentDeletes <= 0 {
		g.MaxConcurrentDeletes = defaultMaxConcurrentDeletes
	}
	if g.MaxConcurrentOperations <= 0 {
		g.MaxConcurrentOperations = defaultMaxConcurrentOperations
	}

	return nil
}
