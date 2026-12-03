package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
)

// AgentUnsummoner kills a summoned helper agent: it closes the agent's ACP
// session, removes its sandbox and clears its state so a later summon starts
// fresh. who is the ACP tab id. It is satisfied by the same value wired in as
// the [InteractiveLauncher] in integrated daemon mode, so standalone
// `orch tui` and launchers that cannot unsummon report it unavailable.
type AgentUnsummoner interface {
	UnsummonAgent(ctx context.Context, who string) error
}

// agentUnsummonedMsg carries the result of an UnsummonAgent call back into
// Update.
type agentUnsummonedMsg struct {
	id   string
	kind string
	err  error
}

// unsummonable are the helper agents the daemon starts on demand and does not
// restart, so `u` can remove them from their ACP tab. Task agents belong to
// the orchestrator, and the workingman and step-up agents are always-on.
var unsummonable = map[string]bool{"concierge": true, "sleepy-head": true}

// unsummonTarget is the helper agent behind the selected ACP tab, if it is one
// `u` can remove. why says what is wrong otherwise.
func (m model) unsummonTarget() (id, kind, why string) {
	t, ok := m.acp.selected()
	if !ok {
		return "", "", "no ACP session selected"
	}
	for _, v := range m.sessions {
		if v.TabName == t.id && !v.Terminal {
			if unsummonable[v.AgentName] {
				return t.id, v.AgentName, ""
			}
			return "", "", "u only un-summons helper agents (concierge, sleepy-head), not " + v.AgentName
		}
	}
	return "", "", "u only un-summons helper agents (concierge, sleepy-head)"
}

// askUnsummon is `u` in the ACP tab view: it opens the confirmation for
// removing the selected helper agent.
func (m model) askUnsummon() (tea.Model, tea.Cmd) {
	if _, ok := m.interactive.(AgentUnsummoner); !ok {
		m.acpInputErr = "un-summon unavailable (run the integrated daemon)"
		return m, nil
	}
	id, kind, why := m.unsummonTarget()
	if why != "" {
		m.acpInputErr = why
		return m, nil
	}
	m.unsummonID, m.unsummonKind = id, kind
	return m, nil
}

// handleUnsummonKey processes a keystroke while the un-summon confirmation is
// open. `y` kills the agent; `n`/esc cancels. Any other key is ignored so a
// stray keypress can't remove anything.
func (m model) handleUnsummonKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		id, kind := m.unsummonID, m.unsummonKind
		m.unsummonID, m.unsummonKind = "", ""
		un, ok := m.interactive.(AgentUnsummoner)
		if !ok {
			m.acpInputErr = "un-summon unavailable (run the integrated daemon)"
			return m, nil
		}
		m.statusMsg = "un-summoning " + kind + "…"
		return m, func() tea.Msg {
			return agentUnsummonedMsg{id: id, kind: kind, err: un.UnsummonAgent(context.Background(), id)}
		}
	case "n", "N", "esc":
		m.unsummonID, m.unsummonKind = "", ""
	}
	return m, nil
}

// handleAgentUnsummoned reports the outcome. On success the tab and the
// agent's row leave at once; the daemon's next feed update agrees.
func (m model) handleAgentUnsummoned(msg agentUnsummonedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.statusMsg = "un-summon " + msg.kind + ": " + msg.err.Error()
		m.acpInputErr = m.statusMsg
		return m, nil
	}
	m.acp.remove(msg.id)
	kept := make([]SessionView, 0, len(m.sessions))
	for _, v := range m.sessions {
		if v.TabName != msg.id || v.Terminal {
			kept = append(kept, v)
		}
	}
	m.sessions = kept
	m.sessSel = reconcileSelection(m.sessions, m.sessSel)
	m.statusMsg = "un-summoned " + msg.kind + " and removed its sandbox"
	return m, nil
}

// unsummonPrompt is the confirmation shown in place of the ACP view's hint row.
func (m model) unsummonPrompt() string {
	return "Un-summon " + m.unsummonKind + " (kill it, sbx rm its sandbox)?  y: un-summon  •  n/esc: cancel"
}
