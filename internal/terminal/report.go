package terminal

import (
	"fmt"
	"strings"
)

// Source says where ResolveFrom found the terminal.
type Source string

const (
	// SourceTUI is the terminal the attached TUI reported.
	SourceTUI Source = "tui"
	// SourceEnv is Detect on the resolving process's own environment.
	SourceEnv Source = "env"
	// SourceSettings is the `terminal:` setting in the settings file.
	SourceSettings Source = "settings"
)

// Reported is a terminal as a client (the TUI) detected it in its own
// environment, for a process that runs elsewhere (the daemon) to open tabs in.
type Reported struct {
	// Name is the terminal's settings name (one of Supported), or "" when
	// the client's terminal is not one orch knows.
	Name string `json:"name"`
	// Env holds the variables the Name's launcher needs to target the
	// client's terminal (reportedEnv), as the client saw them.
	Env map[string]string `json:"env,omitempty"`
}

// reportedEnv is, per terminal, the allowlist of variables Report captures:
// what its Launcher reads or the CLI it runs needs to reach the right
// terminal instance. A launcher built by ForReported runs its commands with
// exactly these variables taken from the report.
var reportedEnv = map[string][]string{
	// The rex CLI targets the session in REX_SESSION (or, without one, the
	// block in REX_BLOCK); REX_BIN_DIR picks the binary matching the server.
	"rex": {"REX_SESSION", "REX_BLOCK", "REX_BIN_DIR"},
	// `wezterm cli` finds the GUI through WEZTERM_UNIX_SOCKET and spawns
	// next to WEZTERM_PANE.
	"wezterm": {"WEZTERM_UNIX_SOCKET", "WEZTERM_PANE"},
	// `kitty @` reaches kitty through KITTY_LISTEN_ON when not run from
	// inside one of its windows.
	"kitty": {"KITTY_LISTEN_ON", "KITTY_WINDOW_ID", "KITTY_PID"},
	// `ghostty +new-tab` (Linux) reaches the running instance over the
	// D-Bus session bus; GHOSTTY_BIN_DIR picks the matching binary.
	"ghostty": {"GHOSTTY_BIN_DIR", "DBUS_SESSION_BUS_ADDRESS"},
}

// Report detects the terminal in getenv's environment and captures the
// variables its launcher needs, for sending to a process that will open tabs
// in it. A terminal Detect doesn't recognize yields a zero Reported.
func Report(getenv func(string) string) Reported {
	name := Detect(getenv)
	if name == "" {
		return Reported{}
	}
	r := Reported{Name: name}
	for _, k := range reportedEnv[name] {
		if v := getenv(k); v != "" {
			if r.Env == nil {
				r.Env = map[string]string{}
			}
			r.Env[k] = v
		}
	}
	return r
}

// ForReported returns the Launcher for a reported terminal, set up to target
// it: its commands see the reported variables in place of the resolving
// process's own. It returns nil when r.Name is unsupported.
func ForReported(r Reported) Launcher {
	env := map[string]string{}
	for _, k := range reportedEnv[r.Name] {
		if v, ok := r.Env[k]; ok {
			env[k] = v
		}
	}
	switch r.Name {
	case "ghostty":
		return &Ghostty{Env: env}
	case "wezterm":
		return &WezTerm{Env: env}
	case "kitty":
		return &Kitty{Env: env}
	case "rex":
		return &Rex{Env: env}
	}
	return nil
}

// childEnv builds the `env` arguments that run a command with keys taken
// from env instead of the current process: `-u K` for each key env lacks,
// `K=V` for each it has. A nil env leaves the process's environment alone.
// Keys in unset are removed either way. It returns nil when nothing changes.
func childEnv(env map[string]string, keys []string, unset map[string]bool) []string {
	var drop, set []string
	for _, k := range keys {
		v, ok := env[k]
		switch {
		case unset[k] || (env != nil && !ok):
			drop = append(drop, "-u", k)
		case ok:
			set = append(set, k+"="+v)
		}
	}
	return append(drop, set...)
}

// withEnv returns the program and argv that run name args under childEnv's
// environment changes (via `env`), or name and args unchanged when there are
// none.
func withEnv(env map[string]string, keys []string, unset map[string]bool, name string, args []string) (string, []string) {
	e := childEnv(env, keys, unset)
	if len(e) == 0 {
		return name, args
	}
	return "env", append(append(e, name), args...)
}

// ResolveFrom picks the Launcher for session tabs and says where it came from,
// trying in order:
//
//  1. tui, the terminal reported by the attached TUI (SourceTUI), when tui is
//     non-nil, reports one, and its terminal is supported;
//  2. Detect on getenv, the process's own environment (SourceEnv);
//  3. the `terminal:` setting in the settings file (SourceSettings) at
//     settingsPath, or DefaultSettingsPath when empty.
//
// With none of them it returns an error saying so and how to set the terminal.
func ResolveFrom(tui func() (Reported, bool), getenv func(string) string, settingsPath string) (Launcher, Source, error) {
	var reported *Reported
	if tui != nil {
		if r, ok := tui(); ok {
			if l := ForReported(r); l != nil {
				return l, SourceTUI, nil
			}
			reported = &r
		}
	}
	if name := Detect(getenv); name != "" {
		return ForName(name), SourceEnv, nil
	}
	if settingsPath == "" {
		p, err := DefaultSettingsPath(getenv)
		if err != nil {
			return nil, "", err
		}
		settingsPath = p
	}
	s, err := LoadSettings(settingsPath)
	if err != nil {
		return nil, "", fmt.Errorf("terminal settings: %w", err)
	}
	if s.Terminal != "" {
		return ForName(s.Terminal), SourceSettings, nil
	}
	tuiNote := "no TUI is attached to report its terminal"
	if reported != nil {
		name := reported.Name
		if name == "" {
			name = "unknown"
		}
		tuiNote = fmt.Sprintf("the attached TUI runs in a terminal orch can't open tabs in (%s)", name)
	}
	detected := getenv("TERM_PROGRAM")
	if detected == "" {
		detected = "unknown"
	}
	return nil, "", fmt.Errorf("don't know how to open a terminal tab: %s, and none was detected here (TERM_PROGRAM=%s): run the TUI from %s, or set `terminal: ghostty` in %s",
		tuiNote, detected, strings.Join(Supported, "/"), settingsPath)
}
