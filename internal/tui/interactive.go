package tui

import (
	"context"
	"errors"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/slimslenderslacks/work/internal/terminal"
)

// InteractiveLauncher opens ad-hoc interactive sessions for a work stream, each
// in a new terminal tab titled after the work stream: OpenSession backs
// `:session` (a persistent, resumable claude session). Every method returns
// the session name of the tab it opened. When the work stream's tab
// is already open they focus it instead of opening a second one and return a
// *terminal.AlreadyOpenError alongside the name. The API backend's launcher
// when attached to a daemon; nil in standalone `orch tui` and most tests, where
// the commands report that interactive sessions aren't available.
type InteractiveLauncher interface {
	OpenSession(ctx context.Context, projectPath string) (string, error)
	// OpenOrchDir backs `:orch` (a shell in the work stream's orch directory)
	// and OpenWorkspaceDir backs `:workspace` (a shell at the root of its wsp
	// workspace). Neither provisions anything: a missing directory is an error.
	OpenOrchDir(ctx context.Context, projectPath string) (string, error)
	OpenWorkspaceDir(ctx context.Context, projectPath string) (string, error)
	// OpenIntake backs `:intake`: neovim on a new intake md file in the work
	// stream's intake/ directory, in a terminal pane to the right of the
	// current session (a tab where the terminal has no panes).
	OpenIntake(ctx context.Context, projectPath string) (string, error)
	// OpenTaskWorktreeDir backs `:workspace` from the Tasks pane when the
	// selected task has its own worktree: a shell in that worktree instead.
	OpenTaskWorktreeDir(ctx context.Context, projectPath, taskPath string) (string, error)
	// OpenTaskSession backs `:session` from the Tasks pane when the selected
	// task has its own worktree: the interactive claude session runs there
	// instead of in the shared workspace (docs/explanation/parallel-task-worktrees.md X3).
	OpenTaskSession(ctx context.Context, projectPath, taskPath string) (string, error)
}

// interactiveLaunchedMsg carries the result of an InteractiveLauncher call back
// into Update so the model can report the new tab or surface an error.
type interactiveLaunchedMsg struct {
	kind   string // "session", "task session", "orch", "intake", "workspace" or "worktree" — for the status message
	target string
	err    error
}

// openInteractive kicks off a `:session` (kind "session"), `:orch` (kind
// "orch"), `:intake` (kind "intake") or `:workspace` (kind "workspace") launch. It validates the
// preconditions on the UI goroutine and returns a tea.Cmd that performs the actual launch — which may block on
// workspace provisioning and sandbox creation — off the UI goroutine, reporting
// the outcome via interactiveLaunchedMsg.
func (m model) openInteractive(kind string) (tea.Model, tea.Cmd) {
	if m.interactive == nil {
		m.statusMsg = "interactive sessions not available (attach to a daemon)"
		return m, nil
	}
	if m.projSel == "" {
		m.statusMsg = "no work stream selected"
		return m, nil
	}
	projectPath := m.projSel
	launcher := m.interactive
	// From the Tasks pane, `:workspace` and `:session` open the selected
	// task's own worktree when it has one (docs/explanation/parallel-task-worktrees.md D5,
	// X3): that is where a failed or blocked task's work is.
	taskPath := ""
	if (kind == "workspace" || kind == "session") && m.focus == paneTasks {
		if t, ok := m.selectedTask(); ok && t.Worktree != "" {
			taskPath = t.Path
			if kind == "workspace" {
				kind = "worktree"
			} else {
				kind = "task session"
			}
		}
	}
	m.statusMsg = "opening " + kind + "…"
	return m, func() tea.Msg {
		var (
			target string
			err    error
		)
		ctx := context.Background()
		switch kind {
		case "session":
			target, err = launcher.OpenSession(ctx, projectPath)
		case "orch":
			target, err = launcher.OpenOrchDir(ctx, projectPath)
		case "intake":
			target, err = launcher.OpenIntake(ctx, projectPath)
		case "workspace":
			target, err = launcher.OpenWorkspaceDir(ctx, projectPath)
		case "worktree":
			target, err = launcher.OpenTaskWorktreeDir(ctx, projectPath, taskPath)
		case "task session":
			target, err = launcher.OpenTaskSession(ctx, projectPath, taskPath)
		default:
			err = errors.New("unknown interactive kind " + kind)
		}
		return interactiveLaunchedMsg{kind: kind, target: target, err: err}
	}
}

// handleInteractiveLaunched reports the outcome of a `:session`/`:orch`/`:workspace` launch.
// The launcher has already opened (and the terminal focused) the new tab; when
// the work stream's tab was already open it warns that no second tab was
// opened and that it switched to the existing one instead.
func (m model) handleInteractiveLaunched(msg interactiveLaunchedMsg) (tea.Model, tea.Cmd) {
	var already *terminal.AlreadyOpenError
	switch {
	case errors.As(msg.err, &already):
		m.statusMsg = "⚠ " + msg.kind + " tab for " + already.Title + " is already open — "
		if already.FocusErr != nil {
			m.statusMsg += "switch to it yourself (" + already.FocusErr.Error() + ")"
		} else {
			m.statusMsg += "switched to it"
		}
	case msg.err != nil:
		m.statusMsg = "open " + msg.kind + ": " + msg.err.Error()
	case msg.kind == "intake":
		m.statusMsg = "opened intake editor in a new panel → " + msg.target
	default:
		m.statusMsg = "opened " + msg.kind + " in a new tab → " + msg.target
	}
	return m, nil
}

// selectedTask is the Tasks pane's selected task of the selected project.
func (m model) selectedTask() (TaskView, bool) {
	for _, t := range m.selectedProjectTasks() {
		if t.Path == m.taskSel {
			return t, true
		}
	}
	return TaskView{}, false
}

// ConciergeSummoner starts (or finds) the sandbox-concierge agent, an ACP
// session independent of any work stream, and returns its ACP tab id.
// existing is true when it was already running. Backs `:concierge`. It is a
// separate interface, satisfied by the same value wired in as the
// InteractiveLauncher when attached to a daemon, so standalone `orch tui` and
// launchers that cannot summon simply report it unavailable.
type ConciergeSummoner interface {
	SummonConcierge(ctx context.Context) (id string, existing bool, err error)
}

// conciergeSummonedMsg carries the result of a SummonConcierge call back into
// Update.
type conciergeSummonedMsg struct {
	id       string
	existing bool
	err      error
}

// summonConcierge kicks off `:concierge`. Unlike the work-stream commands it
// needs no selection, so it works from every pane.
func (m model) summonConcierge() (tea.Model, tea.Cmd) {
	summoner, ok := m.interactive.(ConciergeSummoner)
	if !ok || summoner == nil {
		m.statusMsg = "concierge unavailable (attach to a daemon)"
		return m, nil
	}
	m.statusMsg = "summoning the concierge…"
	return m, func() tea.Msg {
		id, existing, err := summoner.SummonConcierge(context.Background())
		return conciergeSummonedMsg{id: id, existing: existing, err: err}
	}
}

// handleConciergeSummoned focuses the concierge's ACP tab. A freshly started
// session's tab appears through the normal ACP discovery a moment later, so
// the id is remembered and selected when it does.
func (m model) handleConciergeSummoned(msg conciergeSummonedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.statusMsg = "concierge: " + msg.err.Error()
		return m, nil
	}
	if m.acpCh == nil {
		m.statusMsg = "concierge running (" + msg.id + ") but the ACP tab view is not available here"
		return m, nil
	}
	m.acpFocusID = msg.id
	m.showACP = true
	if m.acp.selectID(msg.id) {
		m.acpFocusID = ""
	}
	if msg.existing {
		m.statusMsg = "concierge already running — switched to its tab"
	} else {
		m.statusMsg = "summoned the concierge"
	}
	return m, nil
}

// focusPendingACP selects the tab `:concierge` is waiting for once it appears.
func (m *model) focusPendingACP(id string) {
	if m.acpFocusID != "" && m.acpFocusID == id && m.acp.selectID(id) {
		m.acpFocusID = ""
	}
}
