package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/runner"
)

// Interactive session statuses, alongside SessionStatusRunning.
const (
	// SessionStatusExited is an interactive session whose terminal tab has
	// closed. Its sandbox usually still exists and the session can be reopened.
	SessionStatusExited SessionStatus = "exited"
)

const (
	// interactiveSessionAgent is the AgentName of an interactive session's
	// row in the TUI's agents list.
	interactiveSessionAgent = "interactive"
	// interactiveIDPrefix starts the SessionInfo.ID of such a row, so it can
	// never collide with an ACP session's key (a project.yaml path).
	interactiveIDPrefix = "interactive:"
	// maxExitedInteractive bounds how many exited records are kept.
	maxExitedInteractive = 50
)

// Kinds of interactive session.
const (
	InteractiveKindSession   = "session"   // `:session` on a work stream
	InteractiveKindTask      = "task"      // `:session` on a task's worktree
	InteractiveKindConcierge = "concierge" // an `ix-` sandbox
)

// InteractiveSession is one agent the daemon opened in a terminal tab —
// `:session`, a task's `:session`, or a concierge `ix-` sandbox — as opposed to
// an ACP session. The record outlives the tab: it is persisted, so after a TUI
// or daemon restart the session is still listed, running while its tab is open
// and exited once it is not.
type InteractiveSession struct {
	// Name is the tab's session name — the key, and what focuses the tab.
	Name string `json:"name"`
	// Kind is InteractiveKindSession, InteractiveKindTask or
	// InteractiveKindConcierge.
	Kind string `json:"kind"`
	// Sandbox is the sbx sandbox the agent runs in.
	Sandbox string `json:"sandbox"`
	// WorkStream is the work stream it belongs to; empty for a concierge
	// sandbox. Task is set for a task's session.
	WorkStream string `json:"work_stream,omitempty"`
	Task       string `json:"task,omitempty"`
	// Harness is "default" when none was requested; Model likewise.
	Harness string `json:"harness"`
	Model   string `json:"model"`
	// Cwd is the working directory, Mounts every host path mounted.
	Cwd    string   `json:"cwd"`
	Mounts []string `json:"mounts"`
	// MCPs is the static MCP set the sandbox was asked for: null for the
	// runner's default, [] for none. It is kept apart so a restart asks the
	// gateway for the same set. DynamicMCPs is the dynamic-gateway choice
	// (null: the default).
	MCPs        []string `json:"mcps"`
	DynamicMCPs *bool    `json:"dynamic_mcps,omitempty"`
	// StartedAt is when the tab was last opened.
	StartedAt time.Time `json:"started_at"`
	// Status is SessionStatusRunning or SessionStatusExited, derived from
	// the tab when listed; it is not stored.
	Status SessionStatus `json:"status"`
}

// interactiveRegistry holds the interactive sessions, persisted to path (empty:
// memory only).
type interactiveRegistry struct {
	path string

	mu   sync.Mutex
	recs map[string]InteractiveSession
}

func loadInteractiveRegistry(path string) *interactiveRegistry {
	r := &interactiveRegistry{path: path, recs: map[string]InteractiveSession{}}
	if path == "" {
		return r
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return r
	}
	var f struct {
		Sessions []InteractiveSession `json:"sessions"`
	}
	if json.Unmarshal(data, &f) != nil {
		return r
	}
	for _, s := range f.Sessions {
		if s.Name != "" {
			s.Status = ""
			r.recs[s.Name] = s
		}
	}
	return r
}

// saveLocked rewrites the file atomically. Failure is not fatal: the
// registry stays correct in memory.
func (r *interactiveRegistry) saveLocked() {
	if r.path == "" {
		return
	}
	list := make([]InteractiveSession, 0, len(r.recs))
	for _, s := range r.recs {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	data, err := json.MarshalIndent(map[string]any{"sessions": list}, "", "  ")
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(r.path), 0o755) != nil {
		return
	}
	tmp := r.path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) != nil {
		return
	}
	_ = os.Rename(tmp, r.path)
}

// interactiveReg is the daemon's registry, loaded on first use.
func (d *Daemon) interactiveReg() *interactiveRegistry {
	d.interactiveOnce.Do(func() {
		if d.interactive != nil {
			return
		}
		path := ""
		if root := d.sessionsRootOrEmpty(); root != "" {
			path = filepath.Join(filepath.Dir(filepath.Clean(root)), "state", "interactive-sessions.json")
		}
		d.interactive = loadInteractiveRegistry(path)
	})
	return d.interactive
}

// trackInteractive records a sandboxed interactive session that was launched
// (or found already open) as target. Host shells (no sandbox) are not agents
// and are not tracked.
func (d *Daemon) trackInteractive(spec runner.InteractiveSpec, kind, workStream, task string, reopened bool) {
	if spec.SandboxName == "" {
		return
	}
	reg := d.interactiveReg()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	rec, existed := reg.recs[spec.Name]
	if !existed || !reopened {
		rec.StartedAt = time.Now()
	}
	rec.Name, rec.Kind, rec.Sandbox = spec.Name, kind, spec.SandboxName
	rec.WorkStream, rec.Task = workStream, task
	rec.Harness, rec.Model = orDefault(spec.Harness), orDefault(spec.Model)
	rec.Cwd = spec.Cwd
	rec.Mounts = slices.Clone(spec.Workspaces)
	rec.MCPs = slices.Clone(spec.StaticMCPs)
	if spec.DynamicMCPs != nil {
		v := *spec.DynamicMCPs
		rec.DynamicMCPs = &v
	} else {
		rec.DynamicMCPs = nil
	}
	reg.recs[spec.Name] = rec
	reg.trimLocked()
	reg.saveLocked()
}

func orDefault(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "default"
	}
	return s
}

// trimLocked drops the oldest exited records beyond maxExitedInteractive.
func (r *interactiveRegistry) trimLocked() {
	// Liveness is not known here; trimming is by age over all records, and
	// only past a bound far above the number of tabs a person keeps open.
	if len(r.recs) <= 4*maxExitedInteractive {
		return
	}
	list := make([]InteractiveSession, 0, len(r.recs))
	for _, s := range r.recs {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].StartedAt.After(list[j].StartedAt) })
	for _, s := range list[4*maxExitedInteractive:] {
		delete(r.recs, s.Name)
	}
}

// ListInteractiveSessions returns the tracked interactive sessions, oldest
// first, each with Status derived from its terminal tab: running while the tab
// is open, exited otherwise (also when the launcher cannot tell).
func (d *Daemon) ListInteractiveSessions() []InteractiveSession {
	reg := d.interactiveReg()
	reg.mu.Lock()
	out := make([]InteractiveSession, 0, len(reg.recs))
	for _, s := range reg.recs {
		s.Mounts = slices.Clone(s.Mounts)
		s.MCPs = slices.Clone(s.MCPs)
		out = append(out, s)
	}
	reg.mu.Unlock()
	for i := range out {
		out[i].Status = SessionStatusExited
		if open, known := d.runner.InteractiveTabOpen(out[i].Name); known && open {
			out[i].Status = SessionStatusRunning
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].Name < out[j].Name
		}
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// pruneInteractive forgets exited sessions whose sandbox `sbx ls` no longer
// reports. A failed `sbx ls` prunes nothing.
func (d *Daemon) pruneInteractive(ctx context.Context) {
	list, err := d.sandboxLister().List(ctx)
	if err != nil {
		return
	}
	live := map[string]bool{}
	for _, s := range list {
		live[s.Name] = true
	}
	d.pruneInteractiveExcept(live)
}

func (d *Daemon) pruneInteractiveExcept(live map[string]bool) {
	reg := d.interactiveReg()
	reg.mu.Lock()
	var gone []string
	for name, s := range reg.recs {
		if !live[s.Sandbox] {
			gone = append(gone, name)
		}
	}
	reg.mu.Unlock()
	changed := false
	for _, name := range gone {
		if open, known := d.runner.InteractiveTabOpen(name); known && open {
			continue
		}
		reg.mu.Lock()
		delete(reg.recs, name)
		reg.mu.Unlock()
		changed = true
	}
	if changed {
		reg.mu.Lock()
		reg.saveLocked()
		reg.mu.Unlock()
	}
}

// interactiveSessionInfos is ListInteractiveSessions as the sessions pane's
// rows.
func (d *Daemon) interactiveSessionInfos() []SessionInfo {
	recs := d.ListInteractiveSessions()
	out := make([]SessionInfo, 0, len(recs))
	for _, s := range recs {
		project := s.WorkStream
		if project == "" {
			project = s.Kind
		}
		mounts := slices.Clone(s.Mounts)
		// The first mount is the working directory (cf. SessionInfo.Mounts).
		if i := slices.Index(mounts, s.Cwd); i > 0 {
			mounts = append([]string{s.Cwd}, slices.Delete(mounts, i, i+1)...)
		}
		out = append(out, SessionInfo{
			ID:          interactiveIDPrefix + s.Name,
			AgentName:   interactiveSessionAgent,
			Project:     project,
			TabName:     s.Name,
			Status:      s.Status,
			StartedAt:   s.StartedAt,
			TaskName:    s.Task,
			SandboxName: s.Sandbox,
			Harness:     s.Harness,
			Model:       s.Model,
			Mounts:      mounts,
			MCPs:        s.MCPs,
			Terminal:    true,
		})
	}
	return out
}
