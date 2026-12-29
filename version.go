package vcd

import (
	"runtime/debug"

	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
)

const NAME = "fleeting-plugin-vcd"

// Set by the release build through -ldflags; see .goreleaser.yml.
var (
	VERSION   string
	REVISION  string
	REFERENCE string
	BUILT     string
)

// Version identifies this build in --version and in the runner's logs.
var Version = func() plugin.VersionInfo {
	info, _ := debug.ReadBuildInfo()
	return versionInfo(VERSION, REVISION, REFERENCE, BUILT, info)
}()

// versionInfo fills what the release build did not set from Go's build info.
func versionInfo(version, revision, reference, built string, info *debug.BuildInfo) plugin.VersionInfo {
	v := plugin.VersionInfo{Name: NAME, Version: version, Revision: revision, Reference: reference, BuiltAt: built}
	if info != nil {
		if v.Version == "" {
			v.Version = info.Main.Version
		}
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision" && v.Revision == "":
				v.Revision = s.Value
			case s.Key == "vcs.time" && v.BuiltAt == "":
				v.BuiltAt = s.Value
			}
		}
	}
	if v.Version == "" {
		v.Version = "dev"
	}
	return v
}
