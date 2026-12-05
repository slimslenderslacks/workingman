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
// A Rex tab is a "window" of a session: `rex window new` adds one, labelled with
// the tab's title, to the session orch runs in and makes it active. A tab is
// referenced by the window id `--json` prints, and focused with `rex window focus`.
//
// `-s` takes a session target. REX_BLOCK names a block, not a session, so it is
// never passed as one. Inside a Rex terminal orch passes REX_SESSION when it is
// set; otherwise it leaves `-s` out and the CLI falls back to REX_SESSION or the
// only session.
type Rex struct {
	// Binary is the rex binary. Defaults to $REX_BIN_DIR/rex when REX_BIN_DIR
	// is set (it matches the server), else "rex".
	Binary string
	// Getenv reads the environment. Defaults to os.Getenv.
	Getenv func(string) string
	// Run executes commands. Defaults to ExecRunner.
	Run Runner
}

func (r *Rex) Name() string { return "rex" }

func (r *Rex) getenv(k string) string {
	if r.Getenv != nil {
		return r.Getenv(k)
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

func (r *Rex) OpenTab(ctx context.Context, tab Tab) (string, error) {
	if len(tab.Command) == 0 {
		return "", fmt.Errorf("rex: tab %q has no command", tab.Title)
	}
	out, err := run(ctx, r.Run, r.binary(), r.newWindowArgs(tab)...)
	if err != nil {
		return "", fmt.Errorf("rex: open tab %q: %w", tab.Title, err)
	}
	// The window is open either way; without an id FocusTab falls back to
	// the window's label.
	var res struct {
		WindowID string `json:"window_id"`
	}
	_ = json.Unmarshal(out, &res)
	return res.WindowID, nil
}

func (r *Rex) FocusTab(ctx context.Context, ref TabRef) error {
	target := ref.ID
	if target == "" {
		target = ref.Title
	}
	if target == "" {
		return fmt.Errorf("rex: no window id or title to focus: %w", ErrTabNotFound)
	}
	args := append([]string{"window", "focus"}, r.sessionArgs()...)
	if _, err := run(ctx, r.Run, r.binary(), append(args, target)...); err != nil {
		// rex exits 3 when a target is not found (or is ambiguous).
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 3 {
			return fmt.Errorf("rex: focus tab %q: %w: %w", ref.Title, ErrTabNotFound, err)
		}
		return fmt.Errorf("rex: focus tab %q: %w", ref.Title, err)
	}
	return nil
}
