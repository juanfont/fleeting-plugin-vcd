package vcd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfig_SizeOrSizingPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		policy      string
		cpus, cores int
		memory      int64
		want        string
	}{
		"size":              {cpus: 4, cores: 2, memory: 4096},
		"policy":            {policy: "small"},
		"neither":           {want: "missing required plugin config: cpu_count"},
		"incomplete size":   {cpus: 4, cores: 2, want: "missing required plugin config: memory_mb"},
		"policy and cpu":    {policy: "small", cpus: 4, want: "sizing_policy cannot be combined with cpu_count"},
		"policy and memory": {policy: "small", memory: 4096, want: "sizing_policy cannot be combined with cpu_count"},
	} {
		t.Run(name, func(t *testing.T) {
			g := &InstanceGroup{Name: "n", StrURL: "https://vcd.invalid/api", Org: "o", Token: "t", VirtualDatacenter: "v",
				Network: "n", IPAllocationMode: "POOL", InstanceGroupName: "g", VAppNamePrefix: "p", Catalog: "c",
				Template: "t", StorageProfile: "s", SizingPolicy: tc.policy, CPUCount: tc.cpus, CoresPerSocket: tc.cores, MemoryMB: tc.memory}
			err := g.validate()
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}
