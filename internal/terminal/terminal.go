package terminal

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Tab describes a tab to open.
type Tab struct {
	// Title is the tab's title — the work stream's name.
	Title string
	// Dir is the working directory the command starts in.
	Dir string
	// Command is the argv run in the tab. The tab closes when it exits.
	Command []string
	// Placement says whether to open a new tab or a panel beside orch's
	// pane. The zero value is the terminal's default: a panel in Rex, a tab
	// elsewhere.
	Placement Placement
}

// Placement is where a Launcher opens a terminal: in a new tab, or in a
// panel (a split) to the right of the pane orch runs in.
type Placement string

const (
	// PlacementDefault leaves the choice to the terminal: Rex opens a
	// panel, the others a tab.
	PlacementDefault Placement = ""
	// PlacementTab opens a new tab (a window, in Rex).
	PlacementTab Placement = "tab"
	// PlacementPanel splits orch's pane and opens the panel on its right.
	// Terminals that can't split from the outside (Ghostty) open a tab.
	PlacementPanel Placement = "panel"
)

// ParsePlacement parses a placement from a flag or YAML value: "tab",
// "panel", or "" (and "default") for the terminal's default. Case and
// surrounding space are ignored.
func ParsePlacement(s string) (Placement, error) {
	switch p := Placement(strings.ToLower(strings.TrimSpace(s))); p {
	case PlacementDefault, PlacementTab, PlacementPanel:
		return p, nil
	case "default":
		return PlacementDefault, nil
	}
	return "", fmt.Errorf("invalid terminal placement %q: want %q or %q", s, PlacementTab, PlacementPanel)
}

// UnmarshalText implements encoding.TextUnmarshaler with ParsePlacement, so
// a Placement can be read from YAML, JSON or flag.TextVar.
func (p *Placement) UnmarshalText(b []byte) error {
	v, err := ParsePlacement(string(b))
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (p Placement) MarshalText() ([]byte, error) { return []byte(p), nil }

// panel reports whether p asks for a panel, given whether the terminal
// defaults to one.
func (p Placement) panel(byDefault bool) bool {
	if p == PlacementDefault {
		return byDefault
	}
	return p == PlacementPanel
}

// TabRef identifies an open tab for FocusTab: ID is what OpenTab returned
// (empty for terminals that report none); Title is the fallback for them.
type TabRef struct {
	ID    string
	Title string
}

// Launcher opens and focuses tabs in one terminal emulator.
type Launcher interface {
	// Name is the terminal's settings name ("ghostty", "wezterm", "kitty", "rex").
	Name() string
	// OpenTab opens a new tab (or, per tab.Placement, a panel) titled
	// tab.Title running tab.Command, switches to it where the terminal allows
	// that, and returns the terminal's id for it ("" when the terminal
	// reports none). When the tab opened but the
	// switch failed it returns the id with an error wrapping ErrNotFocused.
	OpenTab(ctx context.Context, tab Tab) (string, error)
	// FocusTab brings the referenced tab (or panel) to the front. It returns an error
	// wrapping ErrFocusUnsupported on terminals that cannot switch tabs from
	// the outside, and ErrTabNotFound when the tab is no longer open.
	FocusTab(ctx context.Context, ref TabRef) error
}

var (
	// ErrFocusUnsupported is returned (wrapped) by FocusTab on terminals that
	// can open tabs but give no way to switch to one (Ghostty on Linux).
	ErrFocusUnsupported = errors.New("this terminal cannot switch tabs programmatically")
	// ErrTabNotFound is returned (wrapped) by FocusTab when no open tab
	// matches the reference.
	ErrTabNotFound = errors.New("tab not found")
	// ErrNotFocused is returned (wrapped) by OpenTab when the new tab opened
	// but switching to it failed. The tab is open and its id is valid.
	ErrNotFocused = errors.New("opened the tab but could not switch to it")
)

// Runner runs an external command and returns its combined output. Every
// Launcher shells out through one so tests can capture the argv instead.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner is the production Runner.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func run(ctx context.Context, r Runner, name string, args ...string) ([]byte, error) {
	if r == nil {
		r = ExecRunner
	}
	out, err := r(ctx, name, args...)
	if err != nil {
		return out, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// shellQuote quotes s for a POSIX shell, leaving plainly safe words bare so
// the generated commands stay readable in logs.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./=:,+@%", c)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// shellJoin renders argv as one POSIX shell command line.
func shellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// appleScriptString renders s as a double-quoted AppleScript string literal.
func appleScriptString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
