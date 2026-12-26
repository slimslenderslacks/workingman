package tui

import "time"

// SessionView is the read-only snapshot of one live agent session that the
// sessions pane renders. The daemon owns the real session state and adapts
// its SessionInfo into this shape; the tui package stays decoupled from
// daemon internals so it can be tested in isolation.
type SessionView struct {
	// ID is the stable key used to track selection across refreshes. The
	// daemon hands back the absolute path of the project's project.yaml,
	// but the tui treats it as an opaque string.
	ID        string
	AgentName string
	Project   string
	// TabName is the launcher's session name: the ACP session id for an
	// ACP-backed row (SandboxName set), else the name of the terminal tab the
	// session runs in, which attaching focuses.
	TabName   string
	Status    string
	StartedAt time.Time
	// TaskName is the name of the task the agent is operating on. Set for
	// task/commit agents; empty for project/planning/wolf.
	TaskName string
	// Interactive is true for agent kinds that wait for a human at the
	// claude prompt (the wolf). The sessions pane highlights these
	// rows so the user can see at a glance which sessions need attention.
	Interactive bool
	// SandboxName is the sbx sandbox the session is running in. Set only
	// for ACP-routed sessions (planning / task / commit launched via
	// acp-wrapper); empty for the legacy terminal-tab+sbx-exec path and for the
	// interactive kinds that never use a sandbox. The sessions pane
	// surfaces it in its own column so the user can correlate a row with
	// the underlying `sbx` resource.
	SandboxName string
	// Harness, Model, Mounts, MCPs and MCPDynamic describe how the session's
	// sandbox was set up: the sbx template it was created from, the model the
	// agent runs under, the host paths mounted into it (first = working dir,
	// read-only ones suffixed ":ro"), the MCP servers its gateway was minted
	// with, and whether that gateway is dynamic (mcp-find/mcp-add). All
	// empty/false for a session that does not run in a sandbox.
	Harness    string
	Model      string
	Mounts     []string
	MCPs       []string
	MCPDynamic bool
	// Prompt is the short version of the instructions the session was sent
	// (docs/proposals/agent-extensibility.md X.4), and CustomPrompt marks
	// one that is not embedded-only: a template of it came from a
	// --prompts-dir. Empty/false when unknown.
	Prompt       string
	CustomPrompt bool
	// Terminal marks an interactive session: an agent running in a terminal
	// tab (`:session`, a concierge sandbox) rather than over ACP. It has a
	// SandboxName but attaching focuses its tab (TabName) instead of opening
	// an ACP tab view. Status is "running" while the tab is open, "exited"
	// after.
	Terminal bool
}

// reconcileSelection returns the session ID the pane should keep highlighted
// after a snapshot refresh. If the previously-selected ID still exists, it
// wins; otherwise selection falls back to the first row (or "" when empty).
// Stable selection across refreshes is what makes the live updates feel
// flicker-free — the highlight doesn't jump as the list re-renders.
func reconcileSelection(views []SessionView, prevID string) string {
	if len(views) == 0 {
		return ""
	}
	if prevID != "" {
		for _, v := range views {
			if v.ID == prevID {
				return prevID
			}
		}
	}
	return views[0].ID
}

// moveSelection shifts the current selection by delta rows, clamped to the
// list bounds. An unknown currentID is treated as "before the first row" so
// a single Down keypress lands on row 0.
func moveSelection(views []SessionView, currentID string, delta int) string {
	if len(views) == 0 {
		return ""
	}
	idx := -1
	for i, v := range views {
		if v.ID == currentID {
			idx = i
			break
		}
	}
	if idx < 0 {
		if delta >= 0 {
			return views[0].ID
		}
		return views[len(views)-1].ID
	}
	idx += delta
	if idx < 0 {
		idx = 0
	}
	if idx >= len(views) {
		idx = len(views) - 1
	}
	return views[idx].ID
}
