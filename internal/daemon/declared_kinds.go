package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/slimslenderslacks/work/internal/agent"
)

// DeclaredKindsConfig is the daemon's declared-kinds setup: orch daemon's
// --agents-dir (docs/proposals/agent-extensibility.md K.2).
type DeclaredKindsConfig struct {
	// Dir is the agents dir, one <name>.yaml per declared kind. A missing
	// dir has no kinds.
	Dir string
}

// declaredKindsDebounce is how long the agents-dir watch waits after an
// event before it re-reads, so an editor's write-rename burst is one read.
const declaredKindsDebounce = 200 * time.Millisecond

// WithDeclaredKinds makes the daemon load the declared kinds in cfg.Dir,
// check them against the runner's harness registry and the prompt store, and
// make them the registry agent.ParseKind falls back to. Without it there are
// no declared kinds.
func WithDeclaredKinds(cfg DeclaredKindsConfig) Option {
	return func(d *Daemon) { d.declaredCfg = &cfg }
}

// DeclaredKinds is the daemon's declared-kinds registry; nil without
// WithDeclaredKinds.
func (d *Daemon) DeclaredKinds() *agent.Registry { return d.declared }

// resolveDeclaredKinds builds the registry of WithDeclaredKinds, after
// resolvePrompts so its prompt check sees the daemon's store, and installs it
// for agent.ParseKind before reconcileSessions needs it. The agents dir may
// not overlap a watched root: control dirs are mounted into sandboxes, and a
// kind file there would let an agent declare kinds (X.8).
func (d *Daemon) resolveDeclaredKinds() error {
	cfg := d.declaredCfg
	if cfg == nil || strings.TrimSpace(cfg.Dir) == "" {
		return nil
	}
	abs, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return fmt.Errorf("agents dir %q: %w", cfg.Dir, err)
	}
	for _, r := range d.roots {
		rabs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if within(abs, rabs) || within(rabs, abs) {
			return fmt.Errorf("agents dir %s overlaps watched root %s: control dirs are mounted into sandboxes, and the agents dir never may be; pick a dir outside every --root", abs, rabs)
		}
	}
	d.declared = agent.NewRegistry(abs, d.audit.Log, d.checkDeclaredHarness, d.PromptStore().CheckDeclared)
	agent.UseRegistry(d.declared)
	return nil
}

// checkDeclaredHarness is the registry's harness check: the name must be in
// the runner's harness registry.
func (d *Daemon) checkDeclaredHarness(name string) error {
	if d.runner == nil {
		return nil
	}
	names := d.runner.Registry().Names()
	if !slices.Contains(names, name) {
		return fmt.Errorf("not in the harness registry (available: %s)", strings.Join(names, ", "))
	}
	return nil
}

// beginDeclaredKinds watches the agents dir so that a bad edit is audited
// when the file is saved, not at the next lookup. The dir is watched only
// when it exists at startup; otherwise a later one is picked up by the
// registry's stat pass on access.
func (d *Daemon) beginDeclaredKinds(ctx context.Context) {
	if d.declared == nil {
		return
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		d.audit.Log("agent_registry_watch_error", "err", err.Error())
		return
	}
	if err := w.Add(d.declared.Dir); err != nil {
		w.Close()
		return
	}
	go d.watchDeclaredKinds(ctx, w)
}

// watchDeclaredKinds re-reads the registry, debounced, on any event in the
// agents dir, until ctx is done.
func (d *Daemon) watchDeclaredKinds(ctx context.Context, w *fsnotify.Watcher) {
	defer w.Close()
	var timer *time.Timer
	var fire <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case _, ok := <-w.Events:
			if !ok {
				return
			}
			if timer == nil {
				timer = time.NewTimer(declaredKindsDebounce)
			} else {
				timer.Reset(declaredKindsDebounce)
			}
			fire = timer.C
		case <-fire:
			fire = nil
			d.declared.Refresh()
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			d.audit.Log("agent_registry_watch_error", "err", err.Error())
		}
	}
}
