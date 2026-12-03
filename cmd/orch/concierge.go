package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/slimslenderslacks/work/internal/daemon"
)

// conciergeDirFor is the concierge directory the daemon uses by default:
// ~/.workingman/concierge, beside the sessions root.
func conciergeDirFor(sessionsRoot string) (string, error) {
	dir, err := workingmanDirFor(sessionsRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "concierge"), nil
}

// runConcierge implements `orch concierge`: it asks the running daemon to
// summon the sandbox-concierge agent as an ACP tab (or focus it if it is
// already open) by dropping the summon marker in the concierge directory,
// which the daemon creates while the feature is on.
func runConcierge(args []string, stdout, stderr io.Writer) int {
	fs_ := flag.NewFlagSet("orch concierge", flag.ContinueOnError)
	fs_.SetOutput(stderr)
	dirFlag := fs_.String("concierge-dir", "", "the daemon's --concierge-dir (default ~/.workingman/concierge)")
	sessionsRoot := fs_.String("sessions-root", "", "sessions root the concierge directory sits beside (default ~/.workingman/sessions)")
	fs_.Usage = func() {
		fmt.Fprintln(stderr, "usage: orch concierge [--concierge-dir dir] [--sessions-root dir]")
		fmt.Fprintln(stderr, "  summon the sandbox-concierge agent (an ACP tab that builds interactive sandboxes); the daemon must be running")
	}
	if err := fs_.Parse(args); err != nil {
		return 2
	}
	if fs_.NArg() != 0 {
		fs_.Usage()
		return 2
	}
	dir := *dirFlag
	if dir == "" {
		var err error
		if dir, err = conciergeDirFor(*sessionsRoot); err != nil {
			fmt.Fprintf(stderr, "orch concierge: %v\n", err)
			return 1
		}
	}
	dir = absPath(dir)
	pending, err := daemon.RequestConciergeSummon(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		fmt.Fprintf(stderr, "orch concierge: %s not found: is the daemon running with --concierge (and --acp-kit)?\n", dir)
		return 1
	case err != nil:
		fmt.Fprintf(stderr, "orch concierge: %v\n", err)
		return 1
	case pending:
		fmt.Fprintln(stdout, "a concierge summon is already pending; the daemon will pick it up")
	default:
		fmt.Fprintln(stdout, "concierge summoned; its tab opens in the TUI (focused if it was already running)")
	}
	return 0
}

// conciergeEnabled decides whether the daemon runs the concierge launch
// surface, and says why (for the audit log). Like the workingman agent it needs
// the ACP launcher: the agent is a persistent sandboxed session with
// read-only mounts, which the terminal-tab path cannot provide.
func conciergeEnabled(mode workingmanFlag, acpKit string) (bool, string) {
	switch mode {
	case workingmanOff:
		return false, "--concierge=off"
	case workingmanOn:
		if acpKit == "" {
			return false, "--concierge needs --acp-kit"
		}
		return true, "--concierge"
	}
	if acpKit == "" {
		return false, "auto: no --acp-kit"
	}
	return true, "auto: --acp-kit set"
}

// absPathIfSet is absPath, except that an empty path stays empty (the daemon's
// default applies).
func absPathIfSet(p string) string {
	if p == "" {
		return ""
	}
	return absPath(p)
}

// SummonConcierge backs the TUI's `:concierge`: it starts the concierge ACP
// session, or finds the running one, and returns the id of its ACP tab.
func (l interactiveLauncher) SummonConcierge(ctx context.Context) (string, bool, error) {
	s, existing, err := l.d.SummonConcierge(ctx)
	return s.ID, existing, err
}
