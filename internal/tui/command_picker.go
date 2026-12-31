package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/slimslenderslacks/work/internal/project"
)

// projectCommand is one row of the `:` command-picker menu. key is the
// canonical command name dispatchProjectCommand switches on; label/desc are what
// the menu shows.
type projectCommand struct {
	key   string
	label string
	desc  string
}

// projectCommands is the menu shown after `:` on the work-streams pane, in
// display order. Every entry is a work-stream action; the ones that need a
// selected work stream report "no work stream selected" when run without one
// (dispatchProjectCommand enforces that), so the menu stays complete rather
// than shifting rows as selection changes. There are no letter shortcuts: a
// command only runs once it has been highlighted (j/k or arrows) and confirmed
// with enter, so a stray keystroke can't fire one by accident.
var projectCommands = []projectCommand{
	{"session", "session", "open/resume an interactive claude session"},
	{"wolf", "wolf", "summon the wolf to investigate"},
	{"orch", "orch", "open a terminal in this work stream's orch directory"},
	{"intake", "intake", "open neovim in a panel to the right, on a new intake file for this work stream"},
	{"workspace", "workspace", "open a terminal at this work stream's wsp workspace root (from Tasks: the task's worktree)"},
	{"review", "review", "watch this work stream's PR (or poll it now)"},
	{"merge", "merge", "merge upstream changes into this work stream now"},
	{"cleanup", "cleanup", "prepare this work stream for archiving"},
	{"stop", "stop", "pause this work stream and kill its agents"},
	{"start", "start", "resume a stopped work stream"},
	{"hide", "hide", "hide this work stream (tp shows hidden)"},
	{"show", "show", "unhide a hidden work stream"},
	{"concierge", "concierge", "summon the sandbox concierge (builds interactive sandboxes); not tied to a work stream"},
}

// projectCommandIndex returns the menu row of the command with the given key,
// or 0 if there is none.
func projectCommandIndex(key string) int {
	for i, c := range projectCommands {
		if c.key == key {
			return i
		}
	}
	return 0
}

// selectedProjectMerged reports whether the selected work stream is in the
// `merged` state — the point at which `:cleanup` is the recommended command.
func (m model) selectedProjectMerged() bool {
	for _, p := range m.projects {
		if p.Path == m.projSel {
			return p.Status == project.StatusMerged
		}
	}
	return false
}

// handleCommandPickerKey drives the `:` command menu: j/k (or arrows) move the
// highlight, enter runs the highlighted command, and esc dismisses the menu
// without doing anything. Every other key is ignored — in particular, typing a
// command's first letter does not run it.
func (m model) handleCommandPickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		return m, nil
	case "up", "k":
		if m.cmdPickerIdx > 0 {
			m.cmdPickerIdx--
		}
		return m, nil
	case "down", "j":
		if m.cmdPickerIdx < len(projectCommands)-1 {
			m.cmdPickerIdx++
		}
		return m, nil
	case "enter":
		return m.dispatchProjectCommand(projectCommands[m.cmdPickerIdx].key)
	}
	return m, nil
}

// dispatchProjectCommand runs one work-stream command, chosen from the picker.
// It leaves the picker (mode back to normal) and then performs the command:
// wolf/cleanup act immediately, and dir/session
// launch an interactive window off the UI goroutine. Commands that operate on
// a specific work stream require one to be selected. A new work stream is
// created by dropping a project.md file under the orch root — see the
// daemon's handleProjectSeed — which does not go through a TUI command. New
// tasks are queued by dropping a markdown file into the work stream's intake/
// dir (the daemon's handleIntakeFile); `:intake` opens an editor on a fresh
// intake file there.
func (m model) dispatchProjectCommand(cmd string) (tea.Model, tea.Cmd) {
	m.mode = modeNormal
	switch cmd {
	case "cleanup":
		// `cleanup` sets the work stream's cleanup request flag; the daemon
		// launches the archive agent in response, which commits whatever
		// still needs it; the daemon then pushes and marks the work stream
		// `archive: true`. Immediate — no modal.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Cleanup(m.projSel)
		if err != nil {
			m.statusMsg = "cleanup: " + err.Error()
			return m, nil
		}
		m.statusMsg = "requested cleanup of " + name
	case "wolf":
		// `wolf` flips the work stream to status:blocked; the daemon launches
		// the wolf agent in response. Immediate — no modal.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().SummonWolf(m.projSel)
		if err != nil {
			m.statusMsg = "summon wolf: " + err.Error()
			return m, nil
		}
		m.statusMsg = "summoned the wolf for " + name
	case "review":
		// `review` drives the PR-resolution loop for the selected work stream: on a
		// `done` project it flips to status:reviewing (the daemon arms the PR poll
		// and dispatches the review agent); on a project already `reviewing` it
		// kicks an immediate reconcile instead of waiting out the poll backoff.
		// Immediate — no modal.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, kicked, err := m.projectActions().Review(m.projSel)
		if err != nil {
			m.statusMsg = "review: " + err.Error()
			return m, nil
		}
		if kicked {
			m.statusMsg = "running the review agent now for " + name
		} else {
			m.statusMsg = "watching the PR for " + name
		}
	case "merge":
		// `merge` asks the daemon to run the upstream-merge check now instead of
		// waiting for the periodic poll. Immediate — no modal; if the daemon's
		// guards turn the request away it records why on the project.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Merge(m.projSel)
		if err != nil {
			m.statusMsg = "merge: " + err.Error()
			return m, nil
		}
		m.statusMsg = "checking upstream for " + name
	case "stop":
		// `stop` pauses the selected work stream: the daemon kills every agent
		// session running for it and unregisters its cron/#review schedules.
		// Immediate — no modal, since it's the emergency-brake command.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Stop(m.projSel)
		if err != nil {
			m.statusMsg = "stop: " + err.Error()
			return m, nil
		}
		m.statusMsg = "stopped " + name
	case "start":
		// `start` resumes a work stream `:stop` paused, handing it back to the
		// daemon's normal routing. Immediate — no modal.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Start(m.projSel)
		if err != nil {
			m.statusMsg = "start: " + err.Error()
			return m, nil
		}
		m.statusMsg = "resumed " + name
	case "hide":
		// `hide` takes the work stream out of the gallery. Display only — the
		// daemon keeps running it exactly as before (see project.Project.Hide).
		// Immediate — no modal.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Hide(m.projSel)
		if err != nil {
			m.statusMsg = "hide: " + err.Error()
			return m, nil
		}
		// No selection fix-up here: the card goes away on the next scan (unless
		// `tp` is showing hidden streams), and that snapshot's reconcile moves
		// the cursor to a stream that's still visible.
		m.statusMsg = "hid " + name + " (tp: show hidden)"
	case "show":
		// `show` is `hide`'s inverse. Reaching a hidden work stream to run it
		// on means turning the `tp` toggle on first — that's what puts its card
		// back in the gallery to be selected.
		if m.projSel == "" {
			m.statusMsg = "no work stream selected"
			return m, nil
		}
		name, err := m.projectActions().Show(m.projSel)
		if err != nil {
			m.statusMsg = "show: " + err.Error()
			return m, nil
		}
		m.statusMsg = "showing " + name
	case "concierge":
		return m.summonConcierge()
	case "session":
		return m.openInteractive("session")
	case "orch":
		return m.openInteractive("orch")
	case "intake":
		return m.openInteractive("intake")
	case "workspace":
		return m.openInteractive("workspace")
	default:
		m.statusMsg = "unknown command: " + cmd
	}
	return m, nil
}

// renderCommandPickerModal draws the `:` command menu as a centered modal,
// mirroring the other modals' box style. The highlighted row uses the same
// accent as the sessions pane's selection so the "active choice" reads the same
// way across the UI.
func (m model) renderCommandPickerModal() string {
	merged := m.selectedProjectMerged()
	descs := make([]string, len(projectCommands))
	labelWidth := 0
	for i, c := range projectCommands {
		descs[i] = c.desc
		if merged && c.key == "cleanup" {
			descs[i] = "merged — ready to :cleanup"
		}
		labelWidth = max(labelWidth, lipgloss.Width(c.label))
	}

	// Labels are padded to a common width so the descriptions line up in a
	// column, and the modal is sized to its widest row so no command wraps.
	const sep = "  —  "
	hint := m.withInboxBadge(hintStyle.Render("j/k: move  •  enter: run  •  esc: cancel"))
	contentWidth := lipgloss.Width(hint)
	var b strings.Builder
	b.WriteString(paneTitleStyle.Render("Commands"))
	b.WriteString("\n\n")
	for i, c := range projectCommands {
		marker := "  "
		label := c.label
		if i == m.cmdPickerIdx {
			marker = "▸ "
			label = sessionRowSelectedStyle.Render(label)
		}
		pad := strings.Repeat(" ", labelWidth-lipgloss.Width(c.label))
		line := marker + label + pad + sep + dimStyle.Render(descs[i])
		contentWidth = max(contentWidth, lipgloss.Width(line))
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(hint)

	// lipgloss's Width includes padding but not the border.
	width := contentWidth + modalBorder.GetHorizontalPadding()
	if m.width > 0 && m.width-4 < width {
		width = m.width - 4
	}
	if width < 20 {
		width = 20
	}
	modal := modalBorder.Width(width).Render(b.String())
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, modal)
}
