package terminal

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReport(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want Reported
	}{
		{"rex", map[string]string{
			"REX_BLOCK": "block:01a1", "REX_SESSION": "session:01a1", "REX_BIN_DIR": "/opt/rex/bin",
			// Inherited from the terminal Rex was started from: not captured.
			"GHOSTTY_BIN_DIR": "/x", "HOME": "/home/u",
		}, Reported{Name: "rex", Env: map[string]string{"REX_BLOCK": "block:01a1", "REX_SESSION": "session:01a1", "REX_BIN_DIR": "/opt/rex/bin"}}},
		{"wezterm", map[string]string{"TERM_PROGRAM": "WezTerm", "WEZTERM_UNIX_SOCKET": "/run/wez/sock", "WEZTERM_PANE": "7", "PATH": "/bin"},
			Reported{Name: "wezterm", Env: map[string]string{"WEZTERM_UNIX_SOCKET": "/run/wez/sock", "WEZTERM_PANE": "7"}}},
		{"kitty", map[string]string{"TERM": "xterm-kitty", "KITTY_LISTEN_ON": "unix:/tmp/kitty", "KITTY_WINDOW_ID": "3", "KITTY_PID": "99"},
			Reported{Name: "kitty", Env: map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty", "KITTY_WINDOW_ID": "3", "KITTY_PID": "99"}}},
		{"ghostty", map[string]string{"TERM_PROGRAM": "ghostty", "GHOSTTY_BIN_DIR": "/usr/bin", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus", "GHOSTTY_RESOURCES_DIR": "/usr/share/ghostty"},
			Reported{Name: "ghostty", Env: map[string]string{"GHOSTTY_BIN_DIR": "/usr/bin", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"}}},
		{"ghostty on macOS needs no env", map[string]string{"TERM_PROGRAM": "ghostty"}, Reported{Name: "ghostty"}},
		{"unsupported", map[string]string{"TERM_PROGRAM": "Apple_Terminal", "KITTY_LISTEN_ON": "unix:/tmp/kitty"}, Reported{}},
	}
	for _, c := range cases {
		if got := Report(envOf(c.env)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: Report = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestReportedJSON(t *testing.T) {
	in := Reported{Name: "kitty", Env: map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty"}}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"name":"kitty","env":{"KITTY_LISTEN_ON":"unix:/tmp/kitty"}}` {
		t.Errorf("json = %s", data)
	}
	var out Reported
	if err := json.Unmarshal(data, &out); err != nil || !reflect.DeepEqual(out, in) {
		t.Errorf("round trip = %+v, %v", out, err)
	}
}

func tuiReports(r Reported) func() (Reported, bool) {
	return func() (Reported, bool) { return r, true }
}

func noTUI() (Reported, bool) { return Reported{}, false }

func TestResolveFromTUIWinsOverEnvAndSettings(t *testing.T) {
	l, src, err := ResolveFrom(tuiReports(Reported{Name: "ghostty"}),
		envOf(map[string]string{"TERM_PROGRAM": "kitty"}), writeSettings(t, "terminal: wezterm\n"))
	if err != nil || src != SourceTUI || l.Name() != "ghostty" {
		t.Fatalf("got %v, %q, %v; want ghostty from the TUI", l, src, err)
	}
}

func TestResolveFromEnvWinsOverSettings(t *testing.T) {
	for name, tui := range map[string]func() (Reported, bool){
		"no TUI source":   nil,
		"no TUI attached": noTUI,
		// A TUI in a terminal orch doesn't support doesn't stop the fallback.
		"unsupported TUI": tuiReports(Reported{}),
	} {
		l, src, err := ResolveFrom(tui, envOf(map[string]string{"TERM_PROGRAM": "kitty"}), writeSettings(t, "terminal: ghostty\n"))
		if err != nil || src != SourceEnv || l.Name() != "kitty" {
			t.Errorf("%s: got %v, %q, %v; want kitty from the env", name, l, src, err)
		}
	}
}

func TestResolveFromSettingsAlone(t *testing.T) {
	l, src, err := ResolveFrom(noTUI, envOf(nil), writeSettings(t, "terminal: rex\n"))
	if err != nil || src != SourceSettings || l.Name() != "rex" {
		t.Fatalf("got %v, %q, %v; want rex from settings", l, src, err)
	}
}

func TestResolveFromNone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.yaml")
	l, src, err := ResolveFrom(noTUI, envOf(nil), path)
	if err == nil || l != nil || src != "" {
		t.Fatalf("got %v, %q, %v; want an error", l, src, err)
	}
	for _, want := range []string{"no TUI is attached", "TERM_PROGRAM=unknown", "terminal: ghostty", path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}

	_, _, err = ResolveFrom(tuiReports(Reported{}), envOf(nil), path)
	if err == nil || strings.Contains(err.Error(), "no TUI is attached") || !strings.Contains(err.Error(), "attached TUI runs in a terminal orch can't open tabs in") {
		t.Errorf("unsupported TUI terminal: err = %v", err)
	}
}

func TestForReportedUnsupported(t *testing.T) {
	if l := ForReported(Reported{Name: "alacritty"}); l != nil {
		t.Errorf("ForReported(alacritty) = %v, want nil", l)
	}
}

// A launcher resolved from the TUI's report targets the TUI's terminal: its
// commands run with the reported variables and without the ones the report
// lacks, whatever the resolving process's environment holds.
func TestReportedEnvReachesLauncherCommands(t *testing.T) {
	daemonEnv := envOf(map[string]string{"HOME": "/home/u"})
	resolve := func(r Reported) Launcher {
		t.Helper()
		l, src, err := ResolveFrom(tuiReports(r), daemonEnv, writeSettings(t, ""))
		if err != nil || src != SourceTUI {
			t.Fatalf("resolve %+v: %v, %q, %v", r, l, src, err)
		}
		return l
	}
	tab := Tab{Title: "w", Command: []string{"bash"}}

	t.Run("rex", func(t *testing.T) {
		rex := resolve(Report(envOf(map[string]string{"REX_BLOCK": "block:01a1", "REX_SESSION": "session:tui", "REX_BIN_DIR": "/opt/rex/bin"}))).(*Rex)
		rec := &recorder{out: []string{`{"block_ids":["block:2"]}`}}
		rex.Run = rec.run
		if _, err := rex.OpenTab(context.Background(), tab); err != nil {
			t.Fatal(err)
		}
		// The default panel splits the TUI's own block.
		want := []string{"env", "REX_SESSION=session:tui", "REX_BLOCK=block:01a1", "REX_BIN_DIR=/opt/rex/bin",
			"/opt/rex/bin/rex", "split", "-s", "session:tui", "-b", "block:01a1", "--split", "right", "--label", "w", "--json", "--", "bash"}
		if !reflect.DeepEqual(rec.calls[0], want) {
			t.Errorf("call = %q\nwant   %q", rec.calls[0], want)
		}
	})

	t.Run("rex block only", func(t *testing.T) {
		// No session to target: the block ID must not reach rex as one, from
		// the environment either; it is only the split anchor.
		rex := resolve(Reported{Name: "rex", Env: map[string]string{"REX_BLOCK": "block:01a1"}}).(*Rex)
		rec := &recorder{}
		rex.Run = rec.run
		_, _ = rex.OpenTab(context.Background(), tab)
		want := []string{"env", "-u", "REX_SESSION", "-u", "REX_BLOCK", "-u", "REX_BIN_DIR", "rex", "split", "-b", "block:01a1", "--split", "right", "--label", "w", "--json", "--", "bash"}
		if !reflect.DeepEqual(rec.calls[0], want) {
			t.Errorf("call = %q\nwant   %q", rec.calls[0], want)
		}
	})

	t.Run("wezterm", func(t *testing.T) {
		w := resolve(Reported{Name: "wezterm", Env: map[string]string{"WEZTERM_UNIX_SOCKET": "/run/wez/sock"}}).(*WezTerm)
		rec := &recorder{out: []string{"42\n"}}
		w.Run = rec.run
		if _, err := w.OpenTab(context.Background(), tab); err != nil {
			t.Fatal(err)
		}
		prefix := []string{"env", "-u", "WEZTERM_PANE", "WEZTERM_UNIX_SOCKET=/run/wez/sock", "wezterm", "cli"}
		for i, c := range rec.calls {
			if !reflect.DeepEqual(c[:len(prefix)], prefix) {
				t.Errorf("call %d = %q, want prefix %q", i, c, prefix)
			}
		}
		if len(rec.calls) != 3 {
			t.Errorf("calls = %q, want spawn, set-tab-title, activate-pane", rec.calls)
		}
	})

	t.Run("kitty", func(t *testing.T) {
		k := resolve(Reported{Name: "kitty", Env: map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty", "KITTY_WINDOW_ID": "3", "KITTY_PID": "99"}}).(*Kitty)
		rec := &recorder{}
		k.Run = rec.run
		if err := k.FocusTab(context.Background(), TabRef{ID: "5"}); err != nil {
			t.Fatal(err)
		}
		want := []string{"env", "KITTY_LISTEN_ON=unix:/tmp/kitty", "KITTY_WINDOW_ID=3", "KITTY_PID=99", "kitty", "@", "focus-window", "--match", "id:5"}
		if !reflect.DeepEqual(rec.calls[0], want) {
			t.Errorf("call = %q\nwant   %q", rec.calls[0], want)
		}
	})

	t.Run("ghostty linux", func(t *testing.T) {
		g := resolve(Reported{Name: "ghostty", Env: map[string]string{"GHOSTTY_BIN_DIR": "/usr/local/bin", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"}}).(*Ghostty)
		g.GOOS = "linux"
		rec := &recorder{}
		g.Run = rec.run
		if _, err := g.OpenTab(context.Background(), tab); err != nil {
			t.Fatal(err)
		}
		want := []string{"env", "GHOSTTY_BIN_DIR=/usr/local/bin", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
			"/usr/local/bin/ghostty", "+new-tab", "--title=w", "-e", "bash"}
		if !reflect.DeepEqual(rec.calls[0], want) {
			t.Errorf("call = %q\nwant   %q", rec.calls[0], want)
		}
	})

	t.Run("ghostty macOS", func(t *testing.T) {
		g := resolve(Reported{Name: "ghostty"}).(*Ghostty)
		g.GOOS = "darwin"
		rec := &recorder{out: []string{"tab-1\n"}}
		g.Run = rec.run
		if _, err := g.OpenTab(context.Background(), tab); err != nil {
			t.Fatal(err)
		}
		if rec.calls[0][0] != "osascript" {
			t.Errorf("call = %q, want osascript without env", rec.calls[0])
		}
	})
}

// Launchers not built from a report keep using the process's environment.
func TestUnreportedLaunchersLeaveEnvAlone(t *testing.T) {
	rec := &recorder{}
	k := &Kitty{Run: rec.run}
	_ = k.FocusTab(context.Background(), TabRef{ID: "5"})
	w := &WezTerm{Run: rec.run}
	_ = w.FocusTab(context.Background(), TabRef{ID: "5"})
	g := &Ghostty{GOOS: "linux", Run: rec.run}
	_, _ = g.OpenTab(context.Background(), Tab{Command: []string{"bash"}})
	for _, c := range rec.calls {
		if c[0] == "env" {
			t.Errorf("call %q should run without env", c)
		}
	}
}
