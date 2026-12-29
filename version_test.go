package vcd

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersion_ReleaseBuildUsesLinkerValues(t *testing.T) {
	v := versionInfo("1.2.3", "abc123", "v1.2.3", "2026-01-02T03:04:05Z", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}})
	require.Equal(t, "fleeting-plugin-vcd", v.Name)
	require.Equal(t, "1.2.3", v.Version)
	require.Equal(t, "abc123", v.Revision)
	require.Equal(t, "v1.2.3", v.Reference)
	require.Equal(t, "2026-01-02T03:04:05Z", v.BuiltAt)
}

func TestVersion_OtherBuildsUseBuildInfo(t *testing.T) {
	info := &debug.BuildInfo{
		Main:     debug.Module{Version: "v1.2.3"},
		Settings: []debug.BuildSetting{{Key: "-buildmode", Value: "exe"}, {Key: "vcs.revision", Value: "abc123"}, {Key: "vcs.time", Value: "2026-01-02T03:04:05Z"}},
	}
	v := versionInfo("", "", "", "", info)
	require.Equal(t, "v1.2.3", v.Version)
	require.Equal(t, "abc123", v.Revision)
	require.Equal(t, "2026-01-02T03:04:05Z", v.BuiltAt)
}

func TestVersion_NeverEmpty(t *testing.T) {
	require.Equal(t, "dev", versionInfo("", "", "", "", &debug.BuildInfo{}).Version)
	require.Equal(t, "dev", versionInfo("", "", "", "", nil).Version)
}
