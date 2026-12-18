package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// newTabTerminalDaemon builds a daemon whose runner opens host tabs through a
// real terminal.TabLauncher resolving with Daemon.ResolveTerminal, as cmd/orch
// wires it, with env as the daemon's own environment and no settings file.
func newTabTerminalDaemon(t *testing.T, env map[string]string) (*Daemon, *safeBuf) {
	t.Helper()
	buf := &safeBuf{}
	tabs := &terminal.TabLauncher{StateDir: t.TempDir(), Env: []string{}}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), WithRunner(&runner.Runner{Launcher: tabs}))
	if err != nil {
		t.Fatal(err)
	}
	tabs.Resolve = d.ResolveTerminal
	d.tabTerminal.getenv = func(k string) string { return env[k] }
	d.tabTerminal.settingsPath = filepath.Join(t.TempDir(), "settings.yaml")
	return d, buf
}

// fakeKitty puts a `kitty` on PATH that records its arguments and the
// KITTY_LISTEN_ON it ran with, and prints a window id like `kitty @ launch`.
func fakeKitty(t *testing.T) (record string) {
	t.Helper()
	bin := t.TempDir()
	record = filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"KITTY_LISTEN_ON=$KITTY_LISTEN_ON $*\" >> " + record + "\necho 7\n"
	if err := os.WriteFile(filepath.Join(bin, "kitty"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func TestTabUsesTUIReportedTerminalOverEnv(t *testing.T) {
	record := fakeKitty(t)
	// The daemon itself runs in WezTerm; the attached TUI is in kitty.
	d, buf := newTabTerminalDaemon(t, map[string]string{"TERM_PROGRAM": "WezTerm"})
	d.tuiClients.register("tui-1", terminal.Reported{Name: "kitty", Env: map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty-tui"}}, "bearer")

	dir := t.TempDir()
	if _, err := d.openDirTab(context.Background(), "orch", filepath.Join(t.TempDir(), "my-stream"), dir); err != nil {
		t.Fatalf("openDirTab: %v\naudit:\n%s", err, buf)
	}
	calls, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("kitty never ran: %v", err)
	}
	if !strings.Contains(string(calls), "KITTY_LISTEN_ON=unix:/tmp/kitty-tui @ launch --type=tab") {
		t.Errorf("kitty calls = %q, want a launch against the TUI's kitty", calls)
	}
	if !strings.Contains(buf.String(), "terminal_resolved terminal=kitty source=tui") {
		t.Errorf("audit lacks terminal_resolved for the TUI's kitty:\n%s", buf)
	}
	got := d.Snapshot().Terminal
	if got == nil || got.Name != "kitty" || got.Source != "tui" || got.Error != "" || got.ResolvedAt.IsZero() {
		t.Errorf("snapshot terminal = %+v, want kitty from tui", got)
	}
}

func TestTabFallsBackToEnvWithoutTUI(t *testing.T) {
	d, buf := newTabTerminalDaemon(t, map[string]string{"TERM_PROGRAM": "WezTerm"})
	l, err := d.ResolveTerminal()
	if err != nil || l.Name() != "wezterm" {
		t.Fatalf("ResolveTerminal() = %v, %v, want wezterm", l, err)
	}
	if !strings.Contains(buf.String(), "terminal_resolved terminal=wezterm source=env") {
		t.Errorf("audit lacks terminal_resolved from env:\n%s", buf)
	}
	if got := d.Snapshot().Terminal; got == nil || got.Name != "wezterm" || got.Source != "env" {
		t.Errorf("snapshot terminal = %+v, want wezterm from env", got)
	}
}

func TestTabLaunchWithNoTerminalSourceFails(t *testing.T) {
	d, buf := newTabTerminalDaemon(t, nil)
	if got := d.Snapshot().Terminal; got != nil {
		t.Errorf("snapshot terminal before any tab = %+v, want none", got)
	}
	_, err := d.openDirTab(context.Background(), "orch", filepath.Join(t.TempDir(), "my-stream"), t.TempDir())
	if err == nil {
		t.Fatal("openDirTab succeeded with no terminal source")
	}
	for _, want := range []string{"no TUI is attached", "terminal: ghostty", "settings.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if !strings.Contains(buf.String(), "terminal_resolve_failed err=") {
		t.Errorf("audit lacks terminal_resolve_failed:\n%s", buf)
	}
	got := d.Snapshot().Terminal
	if got == nil || got.Name != "" || got.Source != "" || !strings.Contains(got.Error, "no TUI is attached") {
		t.Errorf("snapshot terminal = %+v, want the resolve error", got)
	}
	var text strings.Builder
	if err := d.Snapshot().WriteText(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "terminal: none (don't know how to open a terminal tab") {
		t.Errorf("text snapshot lacks the terminal line:\n%s", text.String())
	}
}
