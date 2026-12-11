package main

import (
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
)

func TestFormatVersion(t *testing.T) {
	vcs := &debug.BuildInfo{
		Main: debug.Module{Version: "v0.2.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef"},
			{Key: "vcs.time", Value: "2026-11-30T08:00:00Z"},
		},
	}
	for _, tc := range []struct {
		desc, v, c, d string
		info          *debug.BuildInfo
		want          string
	}{
		{"stamped", "0.1.0", "abc1234def", "2026-12-11T19:00:00Z", vcs, "post-office 0.1.0 (commit abc1234, built 2026-12-11)"},
		{"git describe", "v0.1.0-3-gabc1234-dirty", "abc1234", "2026-12-11T19:00:00Z", nil, "post-office 0.1.0-3-gabc1234-dirty (commit abc1234, built 2026-12-11)"},
		{"go install", "dev", "", "", vcs, "post-office 0.2.0 (commit 0123456, built 2026-11-30)"},
		{"devel build", "dev", "", "", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, "post-office dev"},
		{"nothing", "dev", "", "", nil, "post-office dev"},
		{"unparsed date", "1.0.0", "", "yesterday", nil, "post-office 1.0.0 (built yesterday)"},
	} {
		if got := formatVersion("post-office", tc.v, tc.c, tc.d, tc.info); got != tc.want {
			t.Errorf("%s: formatVersion = %q, want %q", tc.desc, got, tc.want)
		}
	}
}

// main must print the version line for each of its version spellings and
// exit 0, before any other argument handling. main is run in a child of this
// test binary with os.Args replaced.
func TestMainPrintsVersion(t *testing.T) {
	if arg := os.Getenv("VERSION_CHILD_ARG"); arg != "" {
		os.Args = []string{"post-office", arg}
		main()
		return
	}
	for _, arg := range []string{"version", "--version", "-version"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMainPrintsVersion$")
		cmd.Env = append(os.Environ(), "VERSION_CHILD_ARG="+arg)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("post-office %s: %v\n%s", arg, err, out)
		}
		if got := strings.SplitN(string(out), "\n", 2)[0]; got != versionLine("post-office") {
			t.Errorf("post-office %s printed %q, want %q", arg, got, versionLine("post-office"))
		}
	}
}
