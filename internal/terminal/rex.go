package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Rex opens tabs with the `rex` CLI (https://www.superlogical.com/rex/docs/automate/cli).
// By default (and with PlacementPanel) it opens a panel: `rex split` splits
// orch's own block (REX_BLOCK) and puts a new block, labelled with the tab's
// title, on its right. The panel is referenced by the block id `--json`
// prints and focused with `rex block focus`.
//
// With PlacementTab a Rex tab is a "window" of a session: `rex window new`
// adds one, labelled with the tab's title, to the session orch runs in and
// makes it active. A tab is referenced by the window id `--json` prints, and
// focused with `rex window focus`.
//
// OpenTab also focuses the new block or window explicitly, so it takes focus
// even when orch's own window isn't the one in front.
//
// `-s` takes a session target. REX_BLOCK names a block, not a session, so it is
// never passed as one; a panel passes it as the split anchor (`-b`) instead.
// Inside a Rex terminal orch passes REX_SESSION when it is set; otherwise it
// leaves `-s` out and the CLI falls back to REX_SESSION or the only session.
type Rex struct {
	// Binary is the rex binary. Defaults to $REX_BIN_DIR/rex when REX_BIN_DIR
	// is set (it matches the server), else "rex".
	Binary string
	// Getenv reads the environment. Defaults to reading Env when that is
	// set, else os.Getenv.
	Getenv func(string) string
	// Env, when non-nil, is the environment of the Rex terminal to open tabs
	// in (see ForReported): rex runs with its REX_* variables, and without
	// those it lacks, instead of this process's.
	Env map[string]string
	// Run executes commands. Defaults to ExecRunner.
	Run Runner
}

func (r *Rex) Name() string { return "rex" }

func (r *Rex) getenv(k string) string {
	if r.Getenv != nil {
		return r.Getenv(k)
	}
	if r.Env != nil {
		return r.Env[k]
	}
	return os.Getenv(k)
}

func (r *Rex) binary() string {
	if r.Binary != "" {
		return r.Binary
	}
	if dir := r.getenv("REX_BIN_DIR"); dir != "" {
		return filepath.Join(dir, "rex")
	}
	return "rex"
}

// rexCommand returns the program and argv to run for rex args. The rex CLI
// reads REX_SESSION (and, without a session, REX_BLOCK) itself when `-s` is
// absent, so a block ID in either would still reach it as a session target
// ("session target "block:..." not found: ... is a block ID, not a session")
// even though orch never passes it with -s. When the environment holds one,
// the call runs under `env -u` to strip it from the child's environment. With
// Env set, the call also runs under Env's REX_* variables.
func (r *Rex) rexCommand(args []string) (string, []string) {
	unset := map[string]bool{}
	if s := r.getenv("REX_SESSION"); strings.HasPrefix(s, "block:") {
		unset["REX_SESSION"] = true
	}
	if len(r.sessionArgs()) == 0 && r.getenv("REX_BLOCK") != "" {
		unset["REX_BLOCK"] = true
	}
	return withEnv(r.Env, reportedEnv["rex"], unset, r.binary(), args)
}

func (r *Rex) runRex(ctx context.Context, args []string) ([]byte, error) {
	name, argv := r.rexCommand(args)
	return run(ctx, r.Run, name, argv...)
}

// sessionArgs targets orch's Rex session when REX_SESSION names one. A value
// that is a block ID is ignored, as is an unset REX_SESSION: without -s the
// CLI picks the session itself.
func (r *Rex) sessionArgs() []string {
	if s := r.getenv("REX_SESSION"); s != "" && !strings.HasPrefix(s, "block:") {
		return []string{"-s", s}
	}
	return nil
}

// newWindowArgs builds `rex window new [-s SESSION] [--cwd DIR] --json [TITLE] -- <command>`.
func (r *Rex) newWindowArgs(tab Tab) []string {
	args := append([]string{"window", "new"}, r.sessionArgs()...)
	if tab.Dir != "" {
		args = append(args, "--cwd", tab.Dir)
	}
	args = append(args, "--json")
	if tab.Title != "" {
		args = append(args, tab.Title)
	}
	args = append(args, "--")
	return append(args, tab.Command...)
}

// splitArgs builds `rex split [-s SESSION] [-b ANCHOR] --split right [--cwd DIR] [--label TITLE] --json -- <command>`.
func (r *Rex) splitArgs(tab Tab) []string {
	args := append([]string{"split"}, r.sessionArgs()...)
	if b := r.anchorBlock(); b != "" {
		args = append(args, "-b", b)
	}
	args = append(args, "--split", "right")
	if tab.Dir != "" {
		args = append(args, "--cwd", tab.Dir)
	}
	if tab.Title != "" {
		args = append(args, "--label", tab.Title)
	}
	args = append(args, "--json", "--")
	return append(args, tab.Command...)
}

// anchorBlock is the block a panel splits: orch's own, from REX_BLOCK (or a
// block ID found in REX_SESSION). Without one, `rex split` splits the
// focused block.
func (r *Rex) anchorBlock() string {
	if b := r.getenv("REX_BLOCK"); b != "" {
		return b
	}
	if s := r.getenv("REX_SESSION"); strings.HasPrefix(s, "block:") {
		return s
	}
	return ""
}

func (r *Rex) OpenTab(ctx context.Context, tab Tab) (string, error) {
	if len(tab.Command) == 0 {
		return "", fmt.Errorf("rex: tab %q has no command", tab.Title)
	}
	panel := tab.Placement.panel(true)
	what, args := "tab", r.newWindowArgs(tab)
	if panel {
		what, args = "panel", r.splitArgs(tab)
	}
	out, err := r.runRex(ctx, args)
	if err != nil {
		return "", fmt.Errorf("rex: open %s %q: %w\n(ran: %s)", what, tab.Title, err, r.describe(args))
	}
	// The window or block is open either way; without an id FocusTab falls
	// back to its label.
	var res struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	_ = json.Unmarshal(out, &res)
	id := res.WindowID
	if panel {
		id = ""
		if len(res.BlockIDs) > 0 {
			id = res.BlockIDs[0]
		}
	}
	// With neither id nor label there is nothing to target; `window new` and
	// `split` focused the new window or block already.
	if ref := (TabRef{ID: id, Title: tab.Title}); ref != (TabRef{}) {
		if err := r.FocusTab(ctx, ref); err != nil {
			return id, fmt.Errorf("%w: %w", err, ErrNotFocused)
		}
	}
	return id, nil
}

// describe renders the command a failure ran, for error messages.
func (r *Rex) describe(args []string) string {
	name, argv := r.rexCommand(args)
	return shellJoin(append([]string{name}, argv...))
}

// FocusTab focuses a panel's block (`rex block focus`) when ref.ID is a block
// ID, and a tab's window (`rex window focus`) otherwise. A ref with only a
// title is tried as a window label first, then as a block label.
func (r *Rex) FocusTab(ctx context.Context, ref TabRef) error {
	switch {
	case strings.HasPrefix(ref.ID, "block:"):
		return r.focus(ctx, "block", ref.ID, ref.Title)
	case ref.ID != "":
		return r.focus(ctx, "window", ref.ID, ref.Title)
	case ref.Title != "":
		err := r.focus(ctx, "window", ref.Title, ref.Title)
		if errors.Is(err, ErrTabNotFound) {
			err = r.focus(ctx, "block", ref.Title, ref.Title)
		}
		return err
	}
	return fmt.Errorf("rex: no window id or title to focus: %w", ErrTabNotFound)
}

// focus runs `rex <kind> focus [-s SESSION] <target>`, kind being "window"
// or "block".
func (r *Rex) focus(ctx context.Context, kind, target, title string) error {
	args := append([]string{kind, "focus"}, r.sessionArgs()...)
	args = append(args, target)
	if _, err := r.runRex(ctx, args); err != nil {
		// rex exits 3 when a target is not found (or is ambiguous).
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 3 {
			return fmt.Errorf("rex: focus %s %q: %w: %w", kind, title, ErrTabNotFound, err)
		}
		return fmt.Errorf("rex: focus %s %q: %w", kind, title, err)
	}
	return nil
}
