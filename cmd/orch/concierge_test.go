package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/daemon"
)

func TestRunConciergeWritesMarker(t *testing.T) {
	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := runConcierge([]string{"--concierge-dir", dir}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, daemon.ConciergeSummonMarker)); err != nil {
		t.Errorf("marker not written: %v", err)
	}
	out.Reset()
	if code := runConcierge([]string{"--concierge-dir", dir}, &out, &errb); code != 0 || !strings.Contains(out.String(), "already pending") {
		t.Errorf("repeat: exit %d, out %q", code, out.String())
	}
}

func TestRunConciergeDefaultsBesideSessionsRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	dir := filepath.Join(filepath.Dir(root), "concierge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runConcierge([]string{"--sessions-root", root}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, daemon.ConciergeSummonMarker)); err != nil {
		t.Errorf("marker not written: %v", err)
	}
}

func TestRunConciergeUsageAndNoDaemon(t *testing.T) {
	var out, errb bytes.Buffer
	if code := runConcierge([]string{"extra"}, &out, &errb); code != 2 {
		t.Errorf("extra arg: exit %d, want 2", code)
	}
	errb.Reset()
	code := runConcierge([]string{"--concierge-dir", filepath.Join(t.TempDir(), "absent")}, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "is the daemon running") {
		t.Errorf("no daemon: exit %d, stderr %q", code, errb.String())
	}
}

func TestConciergeEnabled(t *testing.T) {
	cases := []struct {
		mode workingmanFlag
		acp  bool
		want bool
	}{
		{workingmanAuto, false, false},
		{workingmanAuto, true, true},
		{workingmanOn, false, false},
		{workingmanOn, true, true},
		{workingmanOff, true, false},
	}
	for _, c := range cases {
		if got, why := conciergeEnabled(c.mode, c.acp); got != c.want || why == "" {
			t.Errorf("conciergeEnabled(%q, %v) = %v, %q; want %v", c.mode, c.acp, got, why, c.want)
		}
	}
}
