package terminal

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// WezTerm opens tabs with `wezterm cli`, which talks to the running WezTerm GUI
// (WEZTERM_UNIX_SOCKET, set in every WezTerm pane). A tab is referenced by the
// pane id `spawn` prints. `spawn` doesn't reliably activate the new pane, so
// OpenTab follows it with `activate-pane`. With PlacementPanel it runs
// `split-pane --right` instead, which splits WEZTERM_PANE (orch's pane) and
// prints the new pane's id; the panel is left untitled, since a tab title
// would rename orch's own tab.
type WezTerm struct {
	// Binary is the wezterm binary. Defaults to "wezterm".
	Binary string
	// Env, when non-nil, is the environment of the WezTerm pane to open tabs
	// next to (see ForReported): `wezterm cli` runs with its WEZTERM_*
	// variables, and without those it lacks, instead of this process's.
	Env map[string]string
	// Run executes commands. Defaults to ExecRunner.
	Run Runner
}

func (w *WezTerm) Name() string { return "wezterm" }

func (w *WezTerm) binary() string {
	if w.Binary != "" {
		return w.Binary
	}
	return "wezterm"
}

// cli runs `wezterm cli <args>` under Env.
func (w *WezTerm) cli(ctx context.Context, args ...string) ([]byte, error) {
	name, argv := withEnv(w.Env, reportedEnv["wezterm"], nil, w.binary(), append([]string{"cli"}, args...))
	return run(ctx, w.Run, name, argv...)
}

// spawnArgs builds the arguments of `wezterm cli spawn [--cwd DIR] -- <command>`.
func (w *WezTerm) spawnArgs(tab Tab) []string {
	args := []string{"spawn"}
	if tab.Dir != "" {
		args = append(args, "--cwd", tab.Dir)
	}
	args = append(args, "--")
	return append(args, tab.Command...)
}

// splitArgs builds the arguments of `wezterm cli split-pane --right [--cwd DIR] -- <command>`.
func (w *WezTerm) splitArgs(tab Tab) []string {
	args := []string{"split-pane", "--right"}
	if tab.Dir != "" {
		args = append(args, "--cwd", tab.Dir)
	}
	args = append(args, "--")
	return append(args, tab.Command...)
}

func (w *WezTerm) OpenTab(ctx context.Context, tab Tab) (string, error) {
	if len(tab.Command) == 0 {
		return "", fmt.Errorf("wezterm: tab %q has no command", tab.Title)
	}
	panel := tab.Placement.panel(false)
	what, args := "tab", w.spawnArgs(tab)
	if panel {
		what, args = "panel", w.splitArgs(tab)
	}
	out, err := w.cli(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("wezterm: open %s %q: %w", what, tab.Title, err)
	}
	pane := strings.TrimSpace(string(out))
	if tab.Title != "" && pane != "" && !panel {
		if _, err := w.cli(ctx, "set-tab-title", "--pane-id", pane, tab.Title); err != nil {
			return pane, fmt.Errorf("wezterm: title tab %q: %w", tab.Title, err)
		}
	}
	if pane != "" {
		if err := w.FocusTab(ctx, TabRef{ID: pane, Title: tab.Title}); err != nil {
			return pane, fmt.Errorf("%w: %w", err, ErrNotFocused)
		}
	}
	return pane, nil
}

func (w *WezTerm) FocusTab(ctx context.Context, ref TabRef) error {
	if ref.ID == "" {
		return fmt.Errorf("wezterm: no pane id for tab %q: %w", ref.Title, ErrTabNotFound)
	}
	if _, err := w.cli(ctx, "activate-pane", "--pane-id", ref.ID); err != nil {
		return fmt.Errorf("wezterm: focus tab %q: %w", ref.Title, err)
	}
	return nil
}

// Kitty opens tabs with kitty's remote-control protocol (`kitty @`), which
// needs `allow_remote_control` (or a `listen_on` socket) in kitty.conf. A tab is
// referenced by the window id `launch` prints. `launch` switches to the new tab
// itself unless given --keep-focus, which OpenTab never passes. With
// PlacementPanel it launches a window with --location=vsplit next to orch's
// window (the reported KITTY_WINDOW_ID, else the active one) instead; kitty only splits it to the right in the
// splits layout, and other layouts place it as they place any new window.
type Kitty struct {
	// Binary is the kitty binary. Defaults to "kitty".
	Binary string
	// Env, when non-nil, is the environment of the kitty window to open tabs
	// from (see ForReported): `kitty @` runs with its KITTY_* variables, and
	// without those it lacks, instead of this process's.
	Env map[string]string
	// Run executes commands. Defaults to ExecRunner.
	Run Runner
}

func (k *Kitty) Name() string { return "kitty" }

func (k *Kitty) binary() string {
	if k.Binary != "" {
		return k.Binary
	}
	return "kitty"
}

// remote runs `kitty <args>` under Env.
func (k *Kitty) remote(ctx context.Context, args ...string) ([]byte, error) {
	name, argv := withEnv(k.Env, reportedEnv["kitty"], nil, k.binary(), args)
	return run(ctx, k.Run, name, argv...)
}

// launchArgs builds `kitty @ launch --type=tab [--tab-title T] [--cwd DIR] <command>`,
// or for a panel `kitty @ launch --type=window --location=vsplit [--next-to id:W] [--title T] [--cwd DIR] <command>`.
func (k *Kitty) launchArgs(tab Tab) []string {
	args := []string{"@", "launch", "--type=tab"}
	if tab.Placement.panel(false) {
		args = []string{"@", "launch", "--type=window", "--location=vsplit"}
		if w := k.Env["KITTY_WINDOW_ID"]; w != "" {
			args = append(args, "--next-to", "id:"+w)
		}
		if tab.Title != "" {
			args = append(args, "--title", tab.Title)
		}
	} else if tab.Title != "" {
		args = append(args, "--tab-title", tab.Title)
	}
	if tab.Dir != "" {
		args = append(args, "--cwd", tab.Dir)
	}
	return append(args, tab.Command...)
}

func (k *Kitty) OpenTab(ctx context.Context, tab Tab) (string, error) {
	if len(tab.Command) == 0 {
		return "", fmt.Errorf("kitty: tab %q has no command", tab.Title)
	}
	out, err := k.remote(ctx, k.launchArgs(tab)...)
	if err != nil {
		return "", fmt.Errorf("kitty: open tab %q (is allow_remote_control on?): %w", tab.Title, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (k *Kitty) FocusTab(ctx context.Context, ref TabRef) error {
	match := "id:" + ref.ID
	if ref.ID == "" {
		match = "title:^" + regexp.QuoteMeta(ref.Title) + "$"
	}
	if _, err := k.remote(ctx, "@", "focus-window", "--match", match); err != nil {
		return fmt.Errorf("kitty: focus tab %q: %w", ref.Title, err)
	}
	return nil
}
