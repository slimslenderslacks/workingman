package main

import (
	"runtime/debug"
	"strings"
	"time"
)

// version, commit and date are stamped at build time with
// -ldflags "-X main.version=... -X main.commit=... -X main.date=..."
// (GoReleaser's default names; the Taskfile passes the same). Unstamped
// builds fall back to the module's build info, so `go install` still reports
// its module version and VCS revision. The other cmd/ binaries carry an
// identical copy of this file so all of them are stamped the same way.
var (
	version = "dev"
	commit  = ""
	date    = ""
)

// versionLine is what `--version` prints for the binary called name, e.g.
// "orch 0.1.0 (commit abc1234, built 2026-12-11)".
func versionLine(name string) string {
	info, _ := debug.ReadBuildInfo()
	return formatVersion(name, version, commit, date, info)
}

// formatVersion builds the version line from the stamped values, filling
// whatever was not stamped from info (which may be nil).
func formatVersion(name, v, c, d string, info *debug.BuildInfo) string {
	if info != nil {
		if (v == "" || v == "dev") && info.Main.Version != "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if c == "" {
					c = s.Value
				}
			case "vcs.time":
				if d == "" {
					d = s.Value
				}
			}
		}
	}
	if v == "" {
		v = "dev"
	}
	v = strings.TrimPrefix(v, "v")
	if len(c) > 7 {
		c = c[:7]
	}
	if t, err := time.Parse(time.RFC3339, d); err == nil {
		d = t.UTC().Format(time.DateOnly)
	}
	var extra []string
	if c != "" {
		extra = append(extra, "commit "+c)
	}
	if d != "" {
		extra = append(extra, "built "+d)
	}
	line := name + " " + v
	if len(extra) > 0 {
		line += " (" + strings.Join(extra, ", ") + ")"
	}
	return line
}
