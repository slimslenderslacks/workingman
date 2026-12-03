package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Concierge launch surface (docs/concierge.md §5-§6). The concierge agent is
// sandboxed, so it reaches the daemon through files: it reads
// info/choices.json and writes requests/<id>.yaml; the executor
// (concierge_exec.go) validates a request, calls OpenConciergeSandbox and
// writes results/<id>.yaml.

// Layout of the concierge directory.
const (
	ConciergeRequestsDir = "requests" // agent-writable
	ConciergeResultsDir  = "results"  // daemon-written, read-only to the agent
	ConciergeInfoDir     = "info"     // holds choices.json, read-only to the agent
	conciergeChoicesFile = "choices.json"
	conciergeKillFile    = "disabled"
	conciergeDirName     = "concierge"
)

// ConciergeConfig configures the concierge launch surface.
type ConciergeConfig struct {
	// Dir is the concierge directory. Empty is <sessions-root>/../concierge.
	Dir string
	// DirRoots are the host directories a launched sandbox may mount from
	// (a mounted workspace must be inside one of them). The daemon's own roots
	// are always allowed too. Candidates for choices.json are their children.
	DirRoots []string
	// MaxPerHour caps launches per hour; 0 is 6.
	MaxPerHour int
	// Home is the operator's home directory, which no workspace may be or
	// contain. Empty is os.UserHomeDir.
	Home string
	// Now and ExecPoll are test seams.
	Now      func() time.Time
	ExecPoll time.Duration
}

// WithConcierge enables the concierge launch executor.
func WithConcierge(cfg ConciergeConfig) Option {
	return func(d *Daemon) { d.concierge = &conciergeAgent{cfg: cfg} }
}

// conciergeAgent is the resolved concierge state.
type conciergeAgent struct {
	cfg  ConciergeConfig
	dir  string
	exec *conciergeExecutor
}

// resolveConcierge fixes the concierge directory and rejects an overlap with
// the watched roots, because the agent writes there.
func (d *Daemon) resolveConcierge() error {
	c := d.concierge
	if c == nil || d.runner == nil {
		return nil
	}
	dir := c.cfg.Dir
	if dir == "" {
		root, err := d.runner.ResolveSessionsRoot()
		if err != nil {
			return fmt.Errorf("concierge: %w", err)
		}
		dir = filepath.Join(filepath.Dir(filepath.Clean(root)), conciergeDirName)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("concierge dir %q: %w", dir, err)
	}
	for _, r := range d.roots {
		rabs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if pathWithin(abs, rabs) || pathWithin(rabs, abs) {
			return fmt.Errorf("concierge dir %s overlaps watched root %s", abs, rabs)
		}
	}
	c.dir = abs
	return nil
}

// beginConcierge starts the executor on its own goroutine.
func (d *Daemon) beginConcierge(ctx context.Context) {
	c := d.concierge
	if c == nil || c.dir == "" {
		return
	}
	e, err := d.newConciergeExecutor()
	if err != nil {
		d.audit.Log("concierge_unavailable", "err", err.Error())
		return
	}
	c.exec = e
	d.audit.Log("concierge_enabled", "dir", c.dir)
	go e.loop(ctx)
}

// ConciergeDir is the resolved concierge directory ("" when not enabled).
func (d *Daemon) ConciergeDir() string {
	if d.concierge == nil {
		return ""
	}
	return d.concierge.dir
}

// pathWithin reports whether p is dir or inside it (both cleaned, absolute).
func pathWithin(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
