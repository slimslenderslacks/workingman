package tui

import (
	"context"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// InteractiveManager restarts and deletes the interactive agents of the
// sessions pane (the rows with SessionView.Terminal set), by tab name. It is
// satisfied by the same value wired in as the [InteractiveLauncher] in
// integrated daemon mode, so standalone `orch tui` and launchers that cannot
// manage report it unavailable.
type InteractiveManager interface {
	// RestartSession reopens the agent in a new terminal tab, attached to its
	// existing sandbox, and returns the tab's session name. An already-open
	// tab is focused and reported as a *terminal.AlreadyOpenError.
	RestartSession(ctx context.Context, name string) (string, error)
	// DeleteSession removes the agent's sandbox and drops it from the list.
	DeleteSession(ctx context.Context, name string) error
}

// interactiveDeletedMsg carries the result of a DeleteSession call back into
// Update.
type interactiveDeletedMsg struct {
	name string
	err  error
}

// selectedSession is the sessions pane's selected row.
func (m model) selectedSession() (SessionView, bool) {
	for _, v := range m.sessions {
		if v.ID == m.sessSel {
			return v, true
		}
	}
	return SessionView{}, false
}

// manageableSession is the selected row when it is an interactive agent whose
// tab is closed: the only rows `r` and `d` act on. why says what is wrong
// otherwise.
func (m model) manageableSession() (v SessionView, why string) {
	if m.focus != paneSessions {
		return SessionView{}, "focus the agents pane to restart or delete an agent"
	}
	v, ok := m.selectedSession()
	switch {
	case !ok:
		return SessionView{}, "no agent selected"
	case !v.Terminal:
		return SessionView{}, "only interactive agents (:session, concierge sandboxes) can be restarted or deleted"
	case v.Status != "exited":
		return SessionView{}, v.TabName + " is still running (enter attaches); close its tab first"
	}
	return v, ""
}

// manageHint is the footer text for the selected row: the keys that work on an
// exited interactive agent, else "".
func (m model) manageHint() string {
	if m.focus != paneSessions || m.interactiveManager() == nil {
		return ""
	}
	if _, why := m.manageableSession(); why != "" {
		return ""
	}
	return "r: restart  •  d: delete"
}

func (m model) interactiveManager() InteractiveManager {
	mgr, _ := m.interactive.(InteractiveManager)
	return mgr
}

// restartSelected is `r` on an exited interactive agent: it opens a new tab on
// the agent's existing sandbox, off the UI goroutine.
func (m model) restartSelected() (tea.Model, tea.Cmd) {
	mgr := m.interactiveManager()
	if mgr == nil {
		m.statusMsg = "restart unavailable (run the integrated daemon)"
		return m, nil
	}
	v, why := m.manageableSession()
	if why != "" {
		m.statusMsg = why
		return m, nil
	}
	m.statusMsg = "restarting " + v.TabName + "…"
	name := v.TabName
	return m, func() tea.Msg {
		target, err := mgr.RestartSession(context.Background(), name)
		return interactiveLaunchedMsg{kind: "agent", target: target, err: err}
	}
}

// askDeleteSelected is `d`: it opens the confirmation for removing the
// selected agent's sandbox.
func (m model) askDeleteSelected() (tea.Model, tea.Cmd) {
	if m.interactiveManager() == nil {
		m.statusMsg = "delete unavailable (run the integrated daemon)"
		return m, nil
	}
	v, why := m.manageableSession()
	if why != "" {
		m.statusMsg = why
		return m, nil
	}
	m.deleteTarget = v
	m.mode = modeConfirmDeleteAgent
	m.statusMsg = ""
	return m, nil
}

// handleConfirmDeleteKey processes a keystroke while the delete confirmation
// is open. `y` removes the sandbox; `n`/esc cancels. Any other key is ignored
// so a stray keypress can't delete anything.
func (m model) handleConfirmDeleteKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		target := m.deleteTarget
		m.mode = modeNormal
		m.deleteTarget = SessionView{}
		mgr := m.interactiveManager()
		if mgr == nil {
			m.statusMsg = "delete unavailable (run the integrated daemon)"
			return m, nil
		}
		m.statusMsg = "deleting " + target.TabName + "…"
		return m, func() tea.Msg {
			return interactiveDeletedMsg{name: target.TabName, err: mgr.DeleteSession(context.Background(), target.TabName)}
		}
	case "n", "N", "esc":
		m.mode = modeNormal
		m.deleteTarget = SessionView{}
		m.statusMsg = ""
	}
	return m, nil
}

// handleInteractiveDeleted reports the outcome of a delete. On success the row
// leaves the list at once; the daemon's next feed update agrees.
func (m model) handleInteractiveDeleted(msg interactiveDeletedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.statusMsg = "delete " + msg.name + ": " + msg.err.Error()
		return m, nil
	}
	kept := make([]SessionView, 0, len(m.sessions))
	for _, v := range m.sessions {
		if !(v.Terminal && v.TabName == msg.name) {
			kept = append(kept, v)
		}
	}
	m.sessions = kept
	m.sessSel = reconcileSelection(m.sessions, m.sessSel)
	m.statusMsg = "deleted " + msg.name + " and its sandbox"
	return m, nil
}

// renderConfirmDeleteModal draws the centered yes/no dialog for `d`.
func (m model) renderConfirmDeleteModal() string {
	v := m.deleteTarget
	var b strings.Builder
	b.WriteString(paneTitleStyle.Render("Delete agent"))
	b.WriteString("\n\n")
	b.WriteString("Delete " + v.TabName + " and remove its sandbox?")
	b.WriteString("\n\n")
	b.WriteString(dimStyle.Render("sandbox: " + v.SandboxName))
	b.WriteString("\n\n")
	b.WriteString(dimStyle.Render("Runs `sbx rm`: the sandbox, and anything in it not on a mounted host path, is gone for good. The agent leaves the list."))
	b.WriteString("\n\n")
	b.WriteString(m.withInboxBadge(hintStyle.Render("y: delete  •  n/esc: cancel")))

	width := 64
	if m.width > 0 && m.width-4 < width {
		width = m.width - 4
	}
	if width < 20 {
		width = 20
	}
	modal := modalBorder.Width(width).Render(b.String())
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, modal)
}
