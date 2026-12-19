package terminal

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// recorder is a Runner that records each invocation and replies with out.
type recorder struct {
	calls [][]string
	out   []string // reply per call, in order; "" when exhausted
}

func (r *recorder) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if len(r.out) >= len(r.calls) {
		return []byte(r.out[len(r.calls)-1]), nil
	}
	return nil, nil
}

var sampleTab = Tab{
	Title:   "widget",
	Dir:     "/ws/widget",
	Command: []string{"sbx", "exec", "-it", "session-widget", "bash", "-lc", `echo "it's"`},
}

func TestGhosttyMacOSOpenTab(t *testing.T) {
	rec := &recorder{out: []string{"tab-123\n"}}
	g := &Ghostty{GOOS: "darwin", Run: rec.run}
	id, err := g.OpenTab(context.Background(), sampleTab)
	if err != nil {
		t.Fatal(err)
	}
	if id != "tab-123" {
		t.Errorf("id = %q, want the id osascript printed", id)
	}
	if len(rec.calls) != 1 || rec.calls[0][0] != "osascript" || rec.calls[0][1] != "-e" {
		t.Fatalf("calls = %v, want one osascript -e", rec.calls)
	}
	script := rec.calls[0][2]
	for _, want := range []string{
		`tell application "Ghostty"`,
		`set initial working directory of cfg to "/ws/widget"`,
		// The command is shell-quoted, then AppleScript-escaped.
		`set command of cfg to "sbx exec -it session-widget bash -lc 'echo \"it'\\''s\"'"`,
		`set t to new tab in front window with configuration cfg`,
		// No Ghostty window yet: open a window instead of failing.
		`if (count of windows) is 0 then`,
		`set w to new window with configuration cfg`,
		`set name override of t to "widget"`,
		// The new tab takes focus, without failing the script if it can't.
		"\t\tset w to front window\n\t\tset t to new tab in front window",
		"\ttry\n\t\tselect tab t\n\t\tactivate window w\n\t\tactivate\n\ton error errMsg\n",
		`return id of t`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
}

func TestGhosttyMacOSOpenTabFocusFailureKeepsTab(t *testing.T) {
	// The script reports a failed switch on a second line after the id.
	rec := &recorder{out: []string{"tab-123\nGhostty got an error:\n  can't activate (-1728)\n"}}
	g := &Ghostty{GOOS: "darwin", Run: rec.run}
	id, err := g.OpenTab(context.Background(), sampleTab)
	if id != "tab-123" || !errors.Is(err, ErrNotFocused) {
		t.Fatalf("id, err = %q, %v; want the id and ErrNotFocused", id, err)
	}
	if !strings.Contains(err.Error(), "can't activate (-1728)") || strings.Contains(err.Error(), "\n") {
		t.Errorf("err = %q, want the script's reason on one line", err)
	}
	if len(rec.calls) != 1 {
		t.Errorf("a failed switch must not retry (that opens a second tab): %d calls", len(rec.calls))
	}
}

func TestGhosttyLinuxOpenTab(t *testing.T) {
	rec := &recorder{}
	g := &Ghostty{GOOS: "linux", Run: rec.run}
	id, err := g.OpenTab(context.Background(), sampleTab)
	if err != nil {
		t.Fatal(err)
	}
	if id != "" {
		t.Errorf("id = %q, want none on linux", id)
	}
	want := []string{"ghostty", "+new-tab", "--working-directory=/ws/widget", "--title=widget", "-e",
		"sbx", "exec", "-it", "session-widget", "bash", "-lc", `echo "it's"`}
	if len(rec.calls) != 1 || !reflect.DeepEqual(rec.calls[0], want) {
		t.Errorf("argv = %q\nwant   %q", rec.calls, want)
	}
}

func TestGhosttyMacOSFocusTab(t *testing.T) {
	rec := &recorder{out: []string{"ok\n"}}
	g := &Ghostty{GOOS: "darwin", Run: rec.run}
	if err := g.FocusTab(context.Background(), TabRef{ID: "tab-123", Title: "widget"}); err != nil {
		t.Fatal(err)
	}
	script := rec.calls[0][2]
	for _, want := range []string{`if id of t is "tab-123" then`, "select tab t", "activate window w"} {
		if !strings.Contains(script, want) {
			t.Errorf("focus script missing %q:\n%s", want, script)
		}
	}

	// Without an id the tab is matched by title.
	rec = &recorder{out: []string{"ok"}}
	g.Run = rec.run
	_ = g.FocusTab(context.Background(), TabRef{Title: "widget"})
	if !strings.Contains(rec.calls[0][2], `if name of t is "widget" then`) {
		t.Errorf("title match missing:\n%s", rec.calls[0][2])
	}

	rec = &recorder{out: []string{"missing"}}
	g.Run = rec.run
	if err := g.FocusTab(context.Background(), TabRef{ID: "gone"}); !errors.Is(err, ErrTabNotFound) {
		t.Errorf("err = %v, want ErrTabNotFound", err)
	}
}

func TestGhosttyLinuxFocusUnsupported(t *testing.T) {
	rec := &recorder{}
	g := &Ghostty{GOOS: "linux", Run: rec.run}
	if err := g.FocusTab(context.Background(), TabRef{Title: "widget"}); !errors.Is(err, ErrFocusUnsupported) {
		t.Errorf("err = %v, want ErrFocusUnsupported", err)
	}
	if len(rec.calls) != 0 {
		t.Errorf("must not shell out: %v", rec.calls)
	}
}

func TestWezTermOpenAndFocus(t *testing.T) {
	rec := &recorder{out: []string{"42\n"}}
	w := &WezTerm{Run: rec.run}
	id, err := w.OpenTab(context.Background(), sampleTab)
	if err != nil || id != "42" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	want := [][]string{
		append([]string{"wezterm", "cli", "spawn", "--cwd", "/ws/widget", "--"}, sampleTab.Command...),
		{"wezterm", "cli", "set-tab-title", "--pane-id", "42", "widget"},
		// spawn may leave the new pane inactive.
		{"wezterm", "cli", "activate-pane", "--pane-id", "42"},
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}

	// A failed activate keeps the pane: ErrNotFocused, with its id.
	calls := 0
	w.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls++
		if args[1] == "activate-pane" {
			return []byte("no such pane"), errors.New("exit status 1")
		}
		return []byte("43\n"), nil
	}
	if id, err := w.OpenTab(context.Background(), sampleTab); id != "43" || !errors.Is(err, ErrNotFocused) {
		t.Errorf("id, err = %q, %v; want the pane id and ErrNotFocused", id, err)
	}

	rec = &recorder{}
	w.Run = rec.run
	if err := w.FocusTab(context.Background(), TabRef{ID: "42"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"wezterm", "cli", "activate-pane", "--pane-id", "42"}; !reflect.DeepEqual(rec.calls[0], want) {
		t.Errorf("focus argv = %q", rec.calls[0])
	}
}

func TestKittyOpenAndFocus(t *testing.T) {
	rec := &recorder{out: []string{"7\n"}}
	k := &Kitty{Run: rec.run}
	id, err := k.OpenTab(context.Background(), sampleTab)
	if err != nil || id != "7" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	// launch focuses the new tab itself: no --keep-focus, no extra call.
	want := append([]string{"kitty", "@", "launch", "--type=tab", "--tab-title", "widget", "--cwd", "/ws/widget"}, sampleTab.Command...)
	if !reflect.DeepEqual(rec.calls, [][]string{want}) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, [][]string{want})
	}

	rec = &recorder{}
	k.Run = rec.run
	_ = k.FocusTab(context.Background(), TabRef{ID: "7"})
	_ = k.FocusTab(context.Background(), TabRef{Title: "a.b"})
	if rec.calls[0][4] != "id:7" || rec.calls[1][4] != `title:^a\.b$` {
		t.Errorf("focus matches = %q, %q", rec.calls[0][4], rec.calls[1][4])
	}
}

func TestOpenTabRequiresCommand(t *testing.T) {
	for _, l := range []Launcher{&Ghostty{GOOS: "darwin"}, &Ghostty{GOOS: "linux"}, &WezTerm{}, &Kitty{}, &Rex{}} {
		if _, err := l.OpenTab(context.Background(), Tab{Title: "x"}); err == nil {
			t.Errorf("%s: expected an error for an empty command", l.Name())
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"bash":        "bash",
		"/ws/a-b_c.d": "/ws/a-b_c.d",
		"":            "''",
		"two words":   "'two words'",
		"it's":        `'it'\''s'`,
		"$HOME":       "'$HOME'",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGhosttyMacOSOpenTabRetriesInNewWindow(t *testing.T) {
	calls := 0
	var scripts []string
	g := &Ghostty{GOOS: "darwin", Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls++
		scripts = append(scripts, args[1])
		if calls == 1 {
			return []byte("Ghostty got an error: Can't continue new tab (-1708)"), errors.New("exit status 1")
		}
		return []byte("win-1\n"), nil
	}}
	id, err := g.OpenTab(context.Background(), sampleTab)
	if err != nil || id != "win-1" {
		t.Fatalf("id, err = %q, %v; want the retry's id", id, err)
	}
	if !strings.Contains(scripts[1], "if true then") || strings.Contains(scripts[1], "count of windows") {
		t.Errorf("retry script should always open a new window:\n%s", scripts[1])
	}
}

func TestGhosttyMacOSOpenTabFailureIsActionable(t *testing.T) {
	g := &Ghostty{GOOS: "darwin", Run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("boom (-1708)"), errors.New("exit status 1")
	}}
	_, err := g.OpenTab(context.Background(), sampleTab)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{`open tab "widget"`, "-1708", "retry in a new window", "Automation"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("error should be one line: %q", err)
	}
}

func TestParsePlacement(t *testing.T) {
	for in, want := range map[string]Placement{
		"": PlacementDefault, "default": PlacementDefault, "tab": PlacementTab,
		"panel": PlacementPanel, " Panel ": PlacementPanel,
	} {
		if got, err := ParsePlacement(in); err != nil || got != want {
			t.Errorf("ParsePlacement(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParsePlacement("split"); err == nil || !strings.Contains(err.Error(), `"split"`) {
		t.Errorf("ParsePlacement(split): err = %v, want an error naming the value", err)
	}
	var p Placement
	if err := p.UnmarshalText([]byte("tab")); err != nil || p != PlacementTab {
		t.Errorf("UnmarshalText(tab) = %q, %v", p, err)
	}
	if err := p.UnmarshalText([]byte("nope")); err == nil || p != PlacementTab {
		t.Errorf("UnmarshalText(nope) = %q, %v; want an error and p unchanged", p, err)
	}
}

func TestGhosttyPanelOpensTab(t *testing.T) {
	// Ghostty can't split from the outside: a panel opens as a tab.
	rec := &recorder{}
	g := &Ghostty{GOOS: "linux", Run: rec.run}
	tab := sampleTab
	tab.Placement = PlacementPanel
	if _, err := g.OpenTab(context.Background(), tab); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 1 || rec.calls[0][1] != "+new-tab" {
		t.Errorf("calls = %q, want one +new-tab", rec.calls)
	}
}

func TestWezTermOpenPanel(t *testing.T) {
	rec := &recorder{out: []string{"44\n"}}
	w := &WezTerm{Run: rec.run, Env: map[string]string{"WEZTERM_UNIX_SOCKET": "/run/wez/sock", "WEZTERM_PANE": "3"}}
	tab := sampleTab
	tab.Placement = PlacementPanel
	id, err := w.OpenTab(context.Background(), tab)
	if err != nil || id != "44" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	// split-pane splits WEZTERM_PANE; no set-tab-title, which would rename
	// orch's own tab.
	env := []string{"env", "WEZTERM_UNIX_SOCKET=/run/wez/sock", "WEZTERM_PANE=3", "wezterm", "cli"}
	want := [][]string{
		append(append(append([]string{}, env...), "split-pane", "--right", "--cwd", "/ws/widget", "--"), sampleTab.Command...),
		append(append([]string{}, env...), "activate-pane", "--pane-id", "44"),
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestKittyOpenPanel(t *testing.T) {
	rec := &recorder{out: []string{"8\n"}}
	k := &Kitty{Run: rec.run, Env: map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty", "KITTY_WINDOW_ID": "3"}}
	tab := sampleTab
	tab.Placement = PlacementPanel
	id, err := k.OpenTab(context.Background(), tab)
	if err != nil || id != "8" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	want := append([]string{"env", "-u", "KITTY_PID", "KITTY_LISTEN_ON=unix:/tmp/kitty", "KITTY_WINDOW_ID=3", "kitty",
		"@", "launch", "--type=window", "--location=vsplit", "--next-to", "id:3", "--title", "widget", "--cwd", "/ws/widget"}, sampleTab.Command...)
	if !reflect.DeepEqual(rec.calls, [][]string{want}) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, [][]string{want})
	}
}
