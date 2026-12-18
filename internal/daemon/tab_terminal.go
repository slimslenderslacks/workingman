package daemon

import (
	"os"
	"sync"

	"github.com/slimslenderslacks/work/internal/terminal"
)

// tabTerminal is how the daemon picks the terminal its tabs open in (the
// --wolf-host wolf, `:session`, the concierge's `ix-` sandboxes: every
// runner.Launcher tab) and what it picked last, for the snapshot.
type tabTerminal struct {
	// getenv and settingsPath are the env and settings sources of
	// terminal.ResolveFrom; nil and "" mean the daemon's own environment and
	// the default settings file. Test seams.
	getenv       func(string) string
	settingsPath string

	mu   sync.Mutex
	last *TerminalSnapshot
}

// ResolveTerminal picks the terminal for a tab the daemon is opening, in
// order: the one reported by the most recently attached, still-connected TUI
// (TUITerminal), the daemon's own environment, the `terminal:` setting in
// settings.yaml (terminal.ResolveFrom). In integrated mode the TUI runs in
// the daemon's process, so the env source is the TUI's terminal. Each call is
// audited (terminal_resolved, or terminal_resolve_failed with the error) and
// recorded as the snapshot's `terminal`. It is the Resolve of the daemon's
// terminal.TabLauncher, so it runs each time a tab is opened or focused.
func (d *Daemon) ResolveTerminal() (terminal.Launcher, error) {
	getenv := d.tabTerminal.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	l, src, err := terminal.ResolveFrom(d.TUITerminal, getenv, d.tabTerminal.settingsPath)
	rec := &TerminalSnapshot{ResolvedAt: d.clock().UTC()}
	if err != nil {
		rec.Error = err.Error()
		d.audit.Log("terminal_resolve_failed", "err", rec.Error)
	} else {
		rec.Name, rec.Source = l.Name(), string(src)
		d.audit.Log("terminal_resolved", "terminal", rec.Name, "source", rec.Source)
	}
	d.tabTerminal.mu.Lock()
	d.tabTerminal.last = rec
	d.tabTerminal.mu.Unlock()
	d.markSnapshotDirty()
	return l, err
}

// lastTerminal returns a copy of the last ResolveTerminal outcome, nil
// before the first tab.
func (d *Daemon) lastTerminal() *TerminalSnapshot {
	d.tabTerminal.mu.Lock()
	defer d.tabTerminal.mu.Unlock()
	if d.tabTerminal.last == nil {
		return nil
	}
	rec := *d.tabTerminal.last
	return &rec
}
