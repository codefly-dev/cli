package cliupdate

import (
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/codefly-dev/core/releaseupdate"
)

const unknownBuildValue = "unknown"

var (
	version   = "development"
	commit    = unknownBuildValue
	buildDate = unknownBuildValue
)

type BuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	Modified  bool   `json:"modified,omitempty"`
}

func CurrentBuildInfo() BuildInfo {
	info := BuildInfo{
		Version:   strings.TrimSpace(version),
		Commit:    strings.TrimSpace(commit),
		BuildDate: strings.TrimSpace(buildDate),
	}
	if info.Version == "development" {
		if metadata, ok := debug.ReadBuildInfo(); ok {
			info.withLocalRevision(metadata.Settings)
		}
	}
	return info
}

// A plain go build stamps its source revision and dirty bit in the binary.
// Keep linker-provided release identity authoritative and do not mistake the
// commit timestamp for the time the binary was built.
func (info *BuildInfo) withLocalRevision(settings []debug.BuildSetting) {
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			if info.Commit == unknownBuildValue || info.Commit == "" {
				info.Commit = setting.Value
			}
		case "vcs.modified":
			info.Modified = setting.Value == "true"
		}
	}
}

func (info BuildInfo) SemanticVersion() (releaseupdate.Version, error) {
	parsed, err := releaseupdate.ParseVersion(info.Version)
	if err != nil {
		return releaseupdate.Version{}, fmt.Errorf("the Codefly build version is not a release version: %w", err)
	}
	return parsed, nil
}

func (info BuildInfo) Released() bool {
	if _, err := info.SemanticVersion(); err != nil {
		return false
	}
	if info.Commit == "" || info.Commit == unknownBuildValue {
		return false
	}
	if info.BuildDate == "" || info.BuildDate == unknownBuildValue {
		return false
	}
	_, err := time.Parse(time.RFC3339, info.BuildDate)
	return err == nil
}
