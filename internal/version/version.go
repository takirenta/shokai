// Package version reports which build of Shokai is running.
//
// Release builds stamp the version in with the linker:
//
//	go build -ldflags "-X shokai/internal/version.Version=v0.2.0" ./cmd/shokai
//
// (optionally also -X shokai/internal/version.Commit=<full sha>,
// for builds made outside a git checkout). A build that was not
// stamped says so: it reports "dev", plus the commit and a dirty
// marker when the Go toolchain recorded them in the binary
// (runtime/debug build info, present for builds from a git working
// tree). It never invents a release number, so a support question
// that starts "which version?" gets an honest answer from
// `shokai version` or the admin system screen.
package version

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// Version is the release version, set only via -ldflags -X (see the
// package comment). Empty in development builds.
var Version = ""

// Commit is an optional -ldflags -X override for the source commit,
// for release builds made from an exported tree where the toolchain
// records no VCS info. When empty, the commit the toolchain embedded
// is used.
var Commit = ""

// Info is everything known about this build. Fields that are not
// known stay empty/false rather than guessed.
type Info struct {
	// Version is the stamped release version, or "dev".
	Version string
	// Commit is the full source commit, or "" if unknown.
	Commit string
	// Dirty reports uncommitted changes in the tree the binary was
	// built from, when the toolchain recorded that.
	Dirty bool
	// BuildTime is the VCS commit time the toolchain recorded
	// (vcs.time, RFC 3339), or "".
	BuildTime string
	// GoVersion is the toolchain that built the binary.
	GoVersion string
}

// Get returns this binary's build info.
func Get() Info {
	settings := map[string]string{}
	goVersion := runtime.Version()
	if bi, ok := debug.ReadBuildInfo(); ok {
		if bi.GoVersion != "" {
			goVersion = bi.GoVersion
		}
		for _, s := range bi.Settings {
			settings[s.Key] = s.Value
		}
	}
	return fromSettings(Version, Commit, settings, goVersion)
}

// fromSettings is Get with its inputs explicit, for tests.
func fromSettings(stampedVersion, stampedCommit string, settings map[string]string, goVersion string) Info {
	info := Info{
		Version:   strings.TrimSpace(stampedVersion),
		Commit:    strings.TrimSpace(stampedCommit),
		Dirty:     settings["vcs.modified"] == "true",
		BuildTime: settings["vcs.time"],
		GoVersion: goVersion,
	}
	if info.Version == "" {
		info.Version = "dev"
	}
	if info.Commit == "" {
		info.Commit = settings["vcs.revision"]
	}
	return info
}

// String is the one-line form, e.g. "v0.2.0 (843a292)",
// "dev (843a292, dirty)", or plain "dev" when nothing else is known.
func (i Info) String() string {
	var extra []string
	if i.Commit != "" {
		extra = append(extra, shortCommit(i.Commit))
	}
	if i.Dirty {
		extra = append(extra, "dirty")
	}
	if len(extra) == 0 {
		return i.Version
	}
	return i.Version + " (" + strings.Join(extra, ", ") + ")"
}

// String returns Get().String().
func String() string { return Get().String() }

func shortCommit(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}
