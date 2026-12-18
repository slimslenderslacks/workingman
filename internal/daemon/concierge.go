package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// Concierge launch surface (docs/explanation/concierge.md §5-§6). The concierge agent is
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

	mu sync.Mutex
	// placement is where a launch opens its terminal when the request names
	// no placement; "" is the terminal's default. Set by
	// SetConciergePlacement.
	placement terminal.Placement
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

// Summoning (docs/explanation/concierge.md §4.2).
const (
	// ConciergeSummonMarker is the create-only file `orch concierge` drops in
	// the concierge directory; the executor consumes it and summons the agent.
	ConciergeSummonMarker = "summon"
	// conciergeScratchName is the agent's scratch directory, a sibling of the
	// concierge directory outside every watched root.
	conciergeScratchName = "concierge-agent"
	conciergeSessionKey  = runner.ConciergeSession
)

// ErrConciergeUnavailable means the daemon cannot summon the concierge: the
// feature is off or the runner has no ACP launcher.
var ErrConciergeUnavailable = errors.New("concierge unavailable (needs --acp-image and --concierge)")

// ConciergeSession describes the live concierge ACP session.
type ConciergeSession struct {
	// Key is the session-map key; ID the ACP session directory name (the TUI
	// focuses the tab by it).
	Key       string
	ID        string
	StartedAt time.Time
}

// ConciergeSession returns the live concierge session, or false when none runs.
func (d *Daemon) ConciergeSession() (ConciergeSession, bool) {
	d.sessionsMu.Lock()
	e, ok := d.sessions[conciergeSessionKey]
	d.sessionsMu.Unlock()
	if !ok {
		return ConciergeSession{}, false
	}
	return ConciergeSession{Key: conciergeSessionKey, ID: e.sess.Name(), StartedAt: e.startedAt}, true
}

// SummonConcierge starts the concierge agent as an ACP session, or returns the
// one already running (existing true) so the caller focuses its tab instead.
// It is not supervised: when the session ends it stays ended until summoned
// again.
func (d *Daemon) SummonConcierge(ctx context.Context) (s ConciergeSession, existing bool, err error) {
	c := d.concierge
	if c == nil || c.dir == "" || d.runner == nil || !d.runner.UsesACP(agent.ConciergeAgent) {
		d.audit.Log("concierge_unavailable", "reason", "feature off or no ACP launcher (--acp-image)")
		return ConciergeSession{}, false, ErrConciergeUnavailable
	}
	if cur, ok := d.ConciergeSession(); ok {
		d.audit.Log("session_skip_duplicate", "kind", agent.ConciergeAgent.String())
		return cur, true, nil
	}
	plan, err := d.conciergePlan()
	if err != nil {
		d.audit.Log("concierge_error", "err", err.Error())
		return ConciergeSession{}, false, err
	}
	started, err := d.startSessionTracked(conciergeSessionKey, plan, func(error) {
		d.audit.Log("concierge_ended")
	})
	if err != nil {
		return ConciergeSession{}, false, err
	}
	cur, ok := d.ConciergeSession()
	if !ok {
		return ConciergeSession{}, false, fmt.Errorf("concierge session did not start")
	}
	if started {
		d.audit.Log("concierge_started", "id", cur.ID)
	}
	return cur, !started, nil
}

// SummonConciergePlaced is SummonConcierge for a summon that names a
// placement (POST /agents/concierge/summon's body): p, "tab", "panel" or
// "default" (the terminal's own), becomes the default placement of the
// concierge's launches first (SetConciergePlacement), so it holds for the
// session summoned and for the one already running alike; "" keeps the
// current default. changed reports that the default moved.
func (d *Daemon) SummonConciergePlaced(ctx context.Context, p string) (s ConciergeSession, existing, changed bool, err error) {
	if p != "" {
		prev := d.ConciergePlacement()
		if err := d.SetConciergePlacement(terminal.Placement(p)); err != nil {
			return ConciergeSession{}, false, false, err
		}
		changed = d.ConciergePlacement() != prev
	}
	s, existing, err = d.SummonConcierge(ctx)
	return s, existing, changed, err
}

// conciergePlan builds the launch Plan: a scratch working dir, the requests
// directory writable, results/info and the candidate roots read-only.
func (d *Daemon) conciergePlan() (runner.Plan, error) {
	c := d.concierge
	root, err := d.runner.ResolveSessionsRoot()
	if err != nil {
		return runner.Plan{}, fmt.Errorf("concierge: %w", err)
	}
	roots := absAll(c.cfg.DirRoots)
	ro := []string{filepath.Join(c.dir, ConciergeResultsDir), filepath.Join(c.dir, ConciergeInfoDir)}
	ro = append(ro, roots...)
	return runner.Plan{
		Kind:           agent.ConciergeAgent,
		WorkingDir:     filepath.Join(filepath.Dir(filepath.Clean(root)), conciergeScratchName),
		SessionName:    conciergeSessionKey,
		Persistent:     true,
		WritableMounts: []string{filepath.Join(c.dir, ConciergeRequestsDir)},
		ReadOnlyMounts: ro,
		Observe:        runner.Observe{ConciergeDir: c.dir, ConciergeRoots: roots},
	}, nil
}

// RequestConciergeSummon asks the running daemon to summon the concierge by
// creating the marker in dir (the concierge directory). It is create-only, so a
// repeated request while one is pending is a no-op (pending true).
func RequestConciergeSummon(dir string) (pending bool, err error) {
	if _, err := os.Stat(dir); err != nil {
		return false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ConciergeSummonMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return true, nil
		}
		return false, err
	}
	defer f.Close()
	_, err = f.WriteString("summon\n")
	return false, err
}

// consumeSummon removes the summon marker and, if it was there, summons.
func (e *conciergeExecutor) consumeSummon(ctx context.Context) {
	if err := os.Remove(filepath.Join(e.dir, ConciergeSummonMarker)); err != nil {
		return
	}
	if _, _, err := e.d.SummonConcierge(ctx); err != nil {
		e.log.Log("concierge_summon_error", "err", err.Error())
	}
}
