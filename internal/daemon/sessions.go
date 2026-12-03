package daemon

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/runner"
)

// SessionStatus is the lifecycle state of a tracked session as the daemon
// sees it. Today every entry in Daemon.sessions is running — the daemon
// removes the entry the moment Wait returns — so this is effectively a
// single-value enum. It is typed so future states (e.g. draining) can be
// added without churning callers.
type SessionStatus string

const (
	SessionStatusRunning SessionStatus = "running"
)

// SessionInfo is the read-only snapshot of one live agent session that the
// TUI's sessions pane renders. Construction goes through ListSessions or
// WatchSessions; callers never build this struct directly.
type SessionInfo struct {
	// ID is the daemon's stable key for the session — the absolute path of
	// the project.yaml driving it (the workingman agent, which has no
	// project, uses the fixed key "workingman-agent", and the Step-Up agent
	// "step-up-agent"). Used by the TUI to diff snapshots and
	// route clicks.
	ID string
	// AgentName is the agent.Kind string ("project", "planning", "task",
	// "wolf", "commit"). Surfaced verbatim in the sessions pane.
	AgentName string
	// Project is the basename of the dir holding the project.yaml — the
	// same identifier the projects gallery uses for that project, so the
	// two panes line up visually.
	Project string
	// TabName is the launcher's session name: the ACP session id for an
	// ACP-backed session, else the name its terminal tab is tracked by.
	// Clicking the row opens the ACP tab view or focuses the terminal tab.
	TabName   string
	Status    SessionStatus
	StartedAt time.Time
	// TaskName is the task this agent is operating on. Populated only for
	// task and commit agents — empty for project/planning/wolf agents,
	// which don't own a single task.
	TaskName string
	// Interactive is true for agent kinds that wait for a human — the wolf.
	// The TUI uses it to flag sessions that won't make progress on their own.
	Interactive bool
	// SandboxName is the sbx sandbox the agent is running inside. Populated
	// only for ACP-routed sessions (the daemon's runner has an AcpLauncher
	// and Runner.UsesACP(kind) — every kind, with the wolf the exception when
	// it runs on the host); empty otherwise, because the
	// legacy terminal-tab + `sbx exec` path treats the sandbox as an implementation
	// detail. Matches the name visible in `sbx ls` — underscores already
	// normalized to hyphens.
	SandboxName string
	// Harness is the sbx template the session's sandbox was created from (cf.
	// task.Task.DisplayHarness), Model the model the agent was launched under
	// (task.ModelDefault when none was requested), and Mounts the host paths
	// mounted into the sandbox — the first is the agent's working directory,
	// read-only ones carry runner.ReadOnlySuffix. MCPs are the servers its MCP
	// gateway was minted with and MCPDynamic whether that gateway also lets the
	// agent mcp-find/mcp-add more. All empty/false for a session that does not
	// run in a sandbox.
	Harness    string
	Model      string
	Mounts     []string
	MCPs       []string
	MCPDynamic bool
	// Terminal marks an interactive session: an agent running in a terminal
	// tab (`:session`, the concierge's sandboxes) rather than over ACP. Its
	// SandboxName is set, but the row attaches by focusing the tab (TabName);
	// Status is running or exited. See interactive_tracking.go.
	Terminal bool
}

// ListSessions returns a snapshot of every session the daemon is currently
// tracking, sorted by StartedAt (oldest first) for stable display order.
// Ties are broken by ID so the order is fully deterministic.
func (d *Daemon) ListSessions() []SessionInfo {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	out := make([]SessionInfo, 0, len(d.sessions))
	for key, entry := range d.sessions {
		project := filepath.Base(filepath.Dir(key))
		if entry.kind == agent.SleepyHeadAgent {
			project = agent.SleepyHeadAgent.String()
		}
		if entry.kind == agent.WorkingmanAgent || entry.kind == agent.StepUpAgent {
			// Not a work stream: its key is not a project path, so Dir/Base of it
			// would label the row ".". Show the agent's own name instead.
			project = entry.kind.String()
		}
		info := SessionInfo{
			ID:          key,
			AgentName:   entry.kind.String(),
			Project:     project,
			TabName:     entry.sess.Name(),
			Status:      SessionStatusRunning,
			StartedAt:   entry.startedAt,
			TaskName:    entry.taskName,
			Interactive: entry.kind.Interactive(),
			Harness:     entry.config.Harness,
			Model:       entry.config.Model,
			Mounts:      slices.Clone(entry.config.Mounts),
			MCPs:        slices.Clone(entry.config.MCPs),
			MCPDynamic:  entry.config.MCPDynamic,
		}
		if d.runner != nil && d.runner.UsesACP(entry.kind) {
			info.SandboxName = runner.ACPSandboxNameFor(entry.kind, key, entry.taskName)
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// listAllSessions is ListSessions followed by the interactive terminal-tab
// sessions: what the TUI's agents pane lists.
func (d *Daemon) listAllSessions() []SessionInfo {
	return append(d.ListSessions(), d.interactiveSessionInfos()...)
}

// WatchSessions polls Daemon.sessions on interval and emits a snapshot
// whenever the result differs from the previous one. The first snapshot is
// emitted immediately. The channel closes when ctx is cancelled.
// interval <= 0 falls back to 200ms — short by default because session
// register/end transitions are user-visible state changes the TUI should
// reflect quickly.
//
// The channel is unbuffered: a slow consumer applies backpressure to the
// poller, matching WatchProjects.
func (d *Daemon) WatchSessions(ctx context.Context, interval time.Duration) <-chan []SessionInfo {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	out := make(chan []SessionInfo)
	go func() {
		defer close(out)
		snap := d.listAllSessions()
		select {
		case out <- snap:
		case <-ctx.Done():
			return
		}
		prev := snap
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				snap := d.listAllSessions()
				if sessionInfoSlicesEqual(prev, snap) {
					continue
				}
				prev = snap
				select {
				case out <- snap:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

func sessionInfoSlicesEqual(a, b []SessionInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sessionInfoEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func sessionInfoEqual(a, b SessionInfo) bool {
	return a.ID == b.ID &&
		a.AgentName == b.AgentName &&
		a.Project == b.Project &&
		a.TabName == b.TabName &&
		a.Status == b.Status &&
		a.StartedAt.Equal(b.StartedAt) &&
		a.TaskName == b.TaskName &&
		a.Interactive == b.Interactive &&
		a.SandboxName == b.SandboxName &&
		a.Harness == b.Harness &&
		a.Model == b.Model &&
		slices.Equal(a.Mounts, b.Mounts) &&
		slices.Equal(a.MCPs, b.MCPs) &&
		a.MCPDynamic == b.MCPDynamic &&
		a.Terminal == b.Terminal
}
