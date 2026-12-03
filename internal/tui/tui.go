package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
	"github.com/slimslenderslacks/work/internal/workspace"
)

type pane int

const (
	paneSessions pane = iota
	paneProjectDetail
	paneProjects
	paneTasks
)

// uiMode is the input mode the TUI is currently capturing keystrokes for.
// Modes don't change pane focus — they layer a modal overlay on top of it.
// modeCommandPicker is the command menu the user gets after pressing `:` on
// the work-streams pane.
type uiMode int

const (
	modeNormal uiMode = iota
	// modeCommandPicker is the menu shown after `:` on the work-streams pane.
	// It lists the project commands (dir/session/wolf/orch/workspace/review/cleanup/archive/
	// stop/start); the user moves with j/k, runs the highlighted one with
	// enter, and cancels with esc. It replaces the old free-form `:command`
	// line so the commands are discoverable rather than memorised.
	modeCommandPicker
	// modeConfirmArchive is the yes/no confirmation shown after `:archive`.
	// On confirm it moves the selected project's tree out of the workspace
	// root into the sibling ~/<root>.backup dir as <name>-<YYYYMMDD-HHMMSS> (UTC); the project then disappears
	// from the gallery on the next scan.
	modeConfirmArchive
	// modeConfirmDeleteAgent is the yes/no confirmation shown by `d` on an
	// exited interactive agent: on confirm its sandbox is removed (sbx rm)
	// and the agent leaves the list (interactive_manage.go).
	modeConfirmDeleteAgent
	// modeInbox is the full-screen post-office inbox (inbox.go), opened with
	// `I` from every mode that isn't typing text and closed with `I` or esc,
	// which return to the mode it was opened from (inboxPrevMode).
	modeInbox
)

type projectsMsg struct {
	views []ProjectView
}

type sessionsMsg struct {
	views []SessionView
}

// chordTimeoutMsg fires chordTimeoutDelay after a "t" keypress if no
// completing key ("l"/"r"/"p") arrives first, clearing the pending chord since
// there's no standalone "t" action left to fall back to. seq must match
// model.pendingSeq for the Update handler to act on it — otherwise it's a
// stale timer left over from a chord that already resolved (or was replaced
// by a new one) before it fired.
type chordTimeoutMsg struct{ seq int }

// chordTimeoutDelay is how long handleNormalKey waits after "t" for a
// completing "l"/"r"/"p" before giving up on the chord. Short enough that typing
// a bare "t" for some other purpose doesn't feel like it's hanging, long
// enough to comfortably type the second key of the "tl"/"tr" chord.
const chordTimeoutDelay = 300 * time.Millisecond

func waitForChordTimeout(seq int) tea.Cmd {
	return tea.Tick(chordTimeoutDelay, func(time.Time) tea.Msg {
		return chordTimeoutMsg{seq: seq}
	})
}

type model struct {
	width      int
	height     int
	focus      pane
	sessions   []SessionView
	sessCh     <-chan []SessionView
	sessLoaded bool
	sessSel    string
	projects   []ProjectView
	projCh     <-chan []ProjectView
	projSel    string // path of the selected project card; empty when unset
	loaded     bool
	attacher   tabAttacher
	statusMsg  string

	// taskSel is the file path of the currently-selected task. Drives the
	// Tasks pane's row highlight. Empty when no task is selected (e.g. the
	// project has no tasks yet); reconciled against the current task list
	// the same way projSel is reconciled against the project list.
	taskSel string

	// zoomed maximizes the focused pane: when set, View renders only the
	// focused pane filling the whole body,
	// and the `z` key toggles it back to the normal stacked layout. Because
	// the maximized pane is always whichever pane has focus, up/down still
	// cycle focus while zoomed — moving the maximize to the next pane rather
	// than exiting — so the user can page through panes full-screen.
	zoomed bool

	// projectRoot is the first --root the caller passed in, used by `:archive`
	// to compute the sibling backup directory. Empty in standalone test models.
	projectRoot string

	// Input-mode state. mode gates which key handler the Update loop hands
	// the next keystroke to. cmdPickerIdx is the highlighted row of the
	// command-picker menu (modeCommandPicker).
	mode         uiMode
	cmdPickerIdx int
	// archiveTarget is the project.yaml path captured when `:archive` opens
	// the confirm modal, so the move acts on the project that was selected at
	// the time even if a background scan reconciles projSel meanwhile.
	archiveTarget string
	// deleteTarget is the agent row `d` opened the delete confirmation for.
	deleteTarget SessionView
	// unsummonID and unsummonKind name the helper agent whose ACP tab `u`
	// opened the un-summon confirmation for; unsummonID is "" when none is open.
	unsummonID, unsummonKind string
	// wspRemover tears down a work stream's wsp workspace as part of
	// `:archive`. Defaulted to the real wsp manager by newModel; tests swap in
	// a fake. A nil remover means "no workspace manager wired in" and archive
	// skips the removal.
	wspRemover control.WorkspaceRemover

	// acp holds the ACP-session tab view: one tab per live non-interactive ACP
	// session, fed by acpCh. showACP toggles the full-window tab view on top of
	// the normal two-pane layout (entered with `a`, left with esc). acpCh is nil
	// in standalone/test models with no ACP source wired in; Run sets it.
	acp     acpTabs
	acpCh   <-chan acpTabEvent
	showACP bool
	// acpToolsExpanded controls whether tool-call blocks show their output in
	// the ACP view. Tool calls render collapsed to a single summary line by
	// default (keeping the transcript readable); the `z` key toggles this to
	// reveal every tool call's output.
	acpToolsExpanded bool
	// acpComposing is true while the user is typing a message into the selected
	// conversational tab (keys are captured as text, not commands). acpInputErr
	// is the last send failure, shown on the message line until the next key.
	// acpSend delivers a typed message to a session's watcher; it is
	// acpInputs.Send in production and swapped in tests.
	acpComposing bool
	acpInputErr  string
	acpSend      func(id, text string) error
	// acpRemove deletes a dead session's on-disk directory when its tab is
	// dismissed (`x`). Run wires it to the sessions root's Store.Remove; nil
	// (standalone/test models) makes dismissal drop the tab only.
	acpRemove func(id string) error

	// interactive opens the ad-hoc `:session` claude window and `:orch` /
	// `:workspace` shells for a work stream. Wired by Run in integrated daemon mode; nil in
	// standalone `orch tui` (and most tests), where those commands report that
	// interactive sessions aren't available.
	interactive InteractiveLauncher
	// acpFocusID is an ACP tab id to select as soon as its tab appears (set by
	// `:concierge` when the session was only just started).
	acpFocusID string

	// leftVisible / rightVisible show or hide the sessions-as-left-column and
	// detail-dashboard-as-right-column panes, flipped by the "tl" / "tr"
	// chords. leftVisible defaults true (sessions are useful at a glance);
	// rightVisible defaults false — the detail pane is opt-in, since most of
	// the time the center column's projects/tasks are all a user needs and
	// the extra half-terminal-width column is better reclaimed for them.
	leftVisible  bool
	rightVisible bool

	// showHidden brings work streams marked `hide: true` back into the gallery,
	// flipped by the "tp" chord. Off by default — that's the whole point of
	// hiding one — and deliberately not persisted: it's a "let me see
	// everything for a moment" toggle (to `:show` something again, or to check
	// what's parked), not a saved preference. m.projects always holds the
	// unfiltered scan; see visibleProjects.
	showHidden bool

	// lastCenterFocus remembers which center-column pane (Projects or Tasks)
	// last held focus, so alt-h/alt-l can return focus there when the user
	// leaves a side column back to the center column. Set in newModel and
	// kept up to date wherever focus moves onto one of the two (see
	// focusLeftColumn / focusRightColumn / cycleCenterFocus /
	// handleCenterClick).
	lastCenterFocus pane

	// pendingKey holds a chord's first keystroke while handleNormalKey waits
	// to see whether the next key completes it. Currently only "t" starts a
	// chord: "l"/"r" resolve it to toggle-left/toggle-right (see leftVisible/
	// rightVisible above) and "p" to toggle hidden work streams (showHidden);
	// any other key means the user wasn't typing a
	// chord at all, so it falls through and is handled normally instead.
	// pendingSeq tags each pending chord so a stale chordTimeoutMsg from an
	// already-resolved (or since-replaced) chord is ignored — see
	// waitForChordTimeout.
	pendingKey string
	pendingSeq int

	// mouseCapture is whether the TUI is capturing the mouse (bubbletea cell
	// motion), flipped at runtime by `m`. Off by default so the terminal's
	// native click-drag selection works and text can be highlighted and
	// copied; everything a click does (focus a pane, select a card/row,
	// attach a session) is also bound to a key. Turning it on enables the
	// click handling in handleMouse. See toggleMouse.
	mouseCapture bool

	// The post-office inbox (inbox.go). inbox is the latest feed snapshot,
	// in display order, fed by inboxCh; inboxStore is where answers and
	// dismissals are claimed. Both are nil in models with no store wired in,
	// and then `I` does nothing. inboxSel is the selected message id,
	// inboxScroll the body's scroll offset, inboxTyping whether keys go to the
	// reply line inboxReply, and inboxErr the last action's error. inboxBell
	// rings the terminal bell when a new operator request arrives.
	inbox         []InboxItem
	inboxCh       <-chan []InboxItem
	inboxStore    InboxStore
	inboxLoaded   bool
	inboxSel      string
	inboxScroll   int
	inboxTyping   bool
	inboxReply    lineInput
	inboxErr      string
	inboxPrevMode uiMode
	inboxBell     bool
}

func newModel(projCh <-chan []ProjectView, sessCh <-chan []SessionView, attacher tabAttacher) model {
	// When no sessions source is wired in (standalone tui mode), short-circuit
	// to the empty state so the pane shows "(none)" instead of an endless
	// "(loading…)".
	return model{
		focus:           paneProjects,
		projCh:          projCh,
		sessCh:          sessCh,
		sessLoaded:      sessCh == nil,
		attacher:        attacher,
		wspRemover:      workspace.NewWsp(),
		leftVisible:     true,
		rightVisible:    false,
		lastCenterFocus: paneProjects,
		acpSend:         acpInputs.Send,
	}
}

func (m model) Init() tea.Cmd {
	var cmds []tea.Cmd
	if m.projCh != nil {
		cmds = append(cmds, waitForProjects(m.projCh))
	}
	if m.sessCh != nil {
		cmds = append(cmds, waitForSessions(m.sessCh))
	}
	if m.acpCh != nil {
		cmds = append(cmds, waitForACP(m.acpCh))
	}
	if m.inboxCh != nil {
		cmds = append(cmds, waitForInbox(m.inboxCh))
	}
	if m.mouseCapture {
		cmds = append(cmds, tea.EnableMouseCellMotion)
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

func waitForProjects(ch <-chan []ProjectView) tea.Cmd {
	return func() tea.Msg {
		views, ok := <-ch
		if !ok {
			return nil
		}
		return projectsMsg{views: views}
	}
}

func waitForSessions(ch <-chan []SessionView) tea.Cmd {
	return func() tea.Msg {
		views, ok := <-ch
		if !ok {
			return nil
		}
		return sessionsMsg{views: views}
	}
}

func waitForACP(ch <-chan acpTabEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return ev
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case projectsMsg:
		m.projects = withIntegrating(msg.views, m.sessions)
		m.loaded = true
		m.projSel = reconcileProjectSelection(m.visibleProjects(), m.projSel)
		m.taskSel = reconcileTaskSelection(m.selectedProjectTasks(), m.taskSel)
		m.sessSel = reconcileSelection(m.sessions, m.sessSel)
		return m, waitForProjects(m.projCh)
	case sessionsMsg:
		m.sessions = msg.views
		m.projects = withIntegrating(m.projects, m.sessions)
		m.sessLoaded = true
		m.sessSel = reconcileSelection(m.sessions, m.sessSel)
		return m, waitForSessions(m.sessCh)
	case acpTabEvent:
		switch msg.kind {
		case acpTabAdded:
			m.acp.upsert(msg.id, msg.title)
			m.acp.setInteractive(msg.id, msg.interactive)
			m.focusPendingACP(msg.id)
		case acpTabStarting:
			m.acp.upsertPlaceholder(msg.id, msg.title)
			m.focusPendingACP(msg.id)
		case acpTabPrompt:
			m.acp.addPrompt(msg.id, msg.text)
		case acpTabStream:
			m.acp.apply(msg.id, msg.ev)
		case acpTabRemoved:
			m.acp.remove(msg.id)
		case acpTabFailed:
			m.acp.markFailed(msg.id, msg.title, msg.text)
		}
		return m, waitForACP(m.acpCh)
	case inboxMsg:
		next, bell := m.applyInbox(msg.items)
		return next, tea.Batch(waitForInbox(next.inboxCh), bell)
	case attachResultMsg:
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("attach %s: %v", msg.target, msg.err)
		} else {
			m.statusMsg = ""
		}
		return m, nil
	case interactiveLaunchedMsg:
		return m.handleInteractiveLaunched(msg)
	case interactiveDeletedMsg:
		return m.handleInteractiveDeleted(msg)
	case conciergeSummonedMsg:
		return m.handleConciergeSummoned(msg)
	case agentUnsummonedMsg:
		return m.handleAgentUnsummoned(msg)
	case chordTimeoutMsg:
		if m.pendingKey == "t" && m.pendingSeq == msg.seq {
			m.pendingKey = ""
		}
		return m, nil
	case tea.MouseMsg:
		// Mouse events get suspended while a modal or the ACP tab view is open —
		// the user is committed to that flow until they leave it.
		if m.mode != modeNormal || m.showACP {
			return m, nil
		}
		return m.handleMouse(msg)
	case tea.KeyMsg:
		// ctrl+c always quits, regardless of mode, so the user can't get
		// trapped in a modal they don't know how to exit.
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		// `I` opens the inbox from every mode that isn't typing text; inside
		// the inbox handleInboxKey treats it as close (or, while typing a
		// reply, as text).
		if m.mode == modeInbox {
			return m.handleInboxKey(msg)
		}
		if msg.String() == "I" && m.canOpenInbox() {
			return m.openInbox(), nil
		}
		// The ACP tab view captures keys whole while it's open, layered on top
		// of any pane focus the normal UI had.
		if m.showACP {
			return m.handleACPKey(msg)
		}
		switch m.mode {
		case modeCommandPicker:
			return m.handleCommandPickerKey(msg)
		case modeConfirmArchive:
			return m.handleConfirmArchiveKey(msg)
		case modeConfirmDeleteAgent:
			return m.handleConfirmDeleteKey(msg)
		}
		return m.handleNormalKey(msg)
	}
	return m, nil
}

// handleNormalKey processes a keystroke when no modal is open. It is the
// original key dispatcher, refactored into its own function so the Update
// loop can route keys to mode-specific handlers when a modal takes over.
func (m model) handleNormalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Resolve a pending "t" chord first. "l"/"r" complete it as a
	// toggle-left/toggle-right column command and "p" as the hidden-work-stream
	// toggle; any other key means the user
	// wasn't typing a "t?" chord at all, so `key` falls through to be
	// handled normally below, exactly as if no chord had been pending.
	if m.pendingKey == "t" {
		m.pendingKey = ""
		switch key {
		case "l":
			m.leftVisible = !m.leftVisible
			m.statusMsg = ""
			return m, nil
		case "r":
			m.rightVisible = !m.rightVisible
			m.statusMsg = ""
			return m, nil
		case "p":
			return m.toggleHiddenProjects(), nil
		}
	}

	switch key {
	case "q":
		return m, tea.Quit
	case ":":
		// `:` opens the command-picker menu regardless of which pane is
		// focused — the menu itself is scoped to the selected project, not to
		// pane focus, so there's no reason to require the work-streams pane
		// to be focused first. The menu replaces the old free-form
		// `:command` line so the commands are discoverable instead of
		// memorised.
		m.mode = modeCommandPicker
		m.cmdPickerIdx = 0
		m.statusMsg = ""
		// A merged project's natural next step is :cleanup, so start the
		// highlight there.
		if m.selectedProjectMerged() {
			m.cmdPickerIdx = projectCommandIndex("cleanup")
		}
	case "a":
		// Open the full-window ACP session tab view. Only meaningful when an
		// ACP source is wired in (daemon mode); a no-op in standalone tui mode.
		if m.acpCh != nil {
			m.showACP = true
			m.statusMsg = ""
		}
	case "k", "h":
		// j/k move the selection (or scroll) WITHIN the focused pane; k is the
		// vim "up" (previous project/task/session), h is kept as a horizontal
		// alias. Pane focus itself moves
		// with alt-j/alt-k (see below). Cursor keys are intentionally unbound.
		m = m.moveSelectionInPane(-1)
		m.statusMsg = ""
	case "j", "l":
		// Next item within the focused pane (j is the vim "down").
		m = m.moveSelectionInPane(1)
		m.statusMsg = ""
	case "t":
		// Might be the start of a "tl"/"tr" chord (toggle the sessions/detail
		// column) or "tp" (toggle hidden work streams) — deferred until the
		// next key, or chordTimeoutDelay,
		// resolves it one way or the other (see the pendingKey check above
		// and the chordTimeoutMsg case in Update).
		m.pendingKey = "t"
		m.pendingSeq++
		m.statusMsg = ""
		return m, waitForChordTimeout(m.pendingSeq)
	case "alt+j", "∆":
		// ⌥j steps focus forward through the two panes stacked in the
		// center column — Projects -> Tasks — wrapping back to Projects. See cycleCenterFocus for the full reasoning. A no-op
		// while focus is already on a side column, since there's no
		// "up/down" relationship between those and the center stack.
		//
		// "∆" is the glyph a default macOS terminal emits for Option-j when
		// Option isn't configured as a Meta key — accepting it too means the
		// binding works out of the box there, while "alt+j" covers terminals
		// that do send Meta.
		m = m.cycleCenterFocus(1)
		m.statusMsg = ""
	case "alt+k", "˚":
		// ⌥k is the mirror of ⌥j: Tasks -> Projects, wrapping back to
		// Tasks. See the "∆" note above for why "˚" (Option-k's glyph) is
		// accepted alongside "alt+k".
		m = m.cycleCenterFocus(-1)
		m.statusMsg = ""
	case "alt+h", "˙":
		// ⌥h always steps focus one column to the left — right (detail pane)
		// -> center -> left (sessions) — never skipping the center column and
		// never wrapping: it stops as soon as focus is on the left column, or
		// on the center column with the left column not visible. See
		// focusLeftColumn/focusCenterColumn.
		switch m.focus {
		case paneProjectDetail:
			m = m.focusCenterColumn()
		case paneProjects, paneTasks:
			m = m.focusLeftColumn()
		}
	case "alt+l", "¬":
		// ⌥l is the mirror image of ⌥h: left -> center -> right, stopping
		// rather than wrapping at the right end.
		switch m.focus {
		case paneSessions:
			m = m.focusCenterColumn()
		case paneProjects, paneTasks:
			m = m.focusRightColumn()
		}
	case "z":
		// Toggle maximize of the focused pane: fill the body with it, or
		// restore the normal stacked layout if it's already maximized.
		m.zoomed = !m.zoomed
		m.statusMsg = ""
	case "m":
		return m.toggleMouse()
	case "y":
		return m.copySelection()
	case "enter":
		if m.focus == paneSessions {
			return m.attachSelected()
		}
	case "r":
		// Restart an exited interactive agent in the agents pane.
		if m.focus == paneSessions {
			return m.restartSelected()
		}
	case "d":
		// Delete one (after a confirmation): sbx rm and drop it from the list.
		if m.focus == paneSessions {
			return m.askDeleteSelected()
		}
	}
	return m, nil
}

// visibleProjects is the gallery's view of the project list: the full scan
// with hidden work streams filtered out, unless the `tp` toggle is on. Every
// place the UI treats the project list as a *list* — rendering the grid,
// moving or reconciling the selection, mapping a click to a card, sizing the
// pane — goes through this, so a hidden stream can never be selected or
// counted while it isn't on screen. Lookups *by path* (selectedProject,
// selectedProjectTasks) still scan m.projects directly: they're resolving a
// selection that the filter already vetted, and going through it again would
// only cost another allocation.
func (m model) visibleProjects() []ProjectView {
	return visibleProjectViews(m.projects, m.showHidden)
}

// toggleHiddenProjects flips the `tp` toggle and re-reconciles the dependent
// selections. Turning it off can pull the selected card out from under the
// cursor (it was a hidden one), so the project selection has to be re-resolved
// against the new list immediately rather than waiting for the next scan —
// and the task selection along with it, since it hangs off whichever project
// ends up selected.
func (m model) toggleHiddenProjects() model {
	m.showHidden = !m.showHidden
	m.projSel = reconcileProjectSelection(m.visibleProjects(), m.projSel)
	m.taskSel = reconcileTaskSelection(m.selectedProjectTasks(), m.taskSel)
	if m.showHidden {
		if n := hiddenProjectCount(m.projects); n > 0 {
			m.statusMsg = fmt.Sprintf("showing %d hidden work stream(s)", n)
			return m
		}
		m.statusMsg = "no work streams are hidden"
		return m
	}
	m.statusMsg = ""
	return m
}

// moveSelectionInPane moves the selection (or scroll position) by delta within
// the currently focused pane: project in Work Streams, task in Tasks, session
// in Agent Sessions. delta is -1 for the
// previous item (left) and +1 for the next (right). Changing the project
// reconciles the dependent task/session selections — mirroring the
// behaviour the up/down keys used to carry before they became pane
// switches. A no-op when focus is on the detail pane — it's a fixed summary,
// not a scrollable buffer.
func (m model) moveSelectionInPane(delta int) model {
	switch m.focus {
	case paneSessions:
		m.sessSel = moveSelection(m.sessions, m.sessSel, delta)
	case paneProjects:
		m.projSel = moveProjectSelection(m.visibleProjects(), m.projSel, delta)
		m.taskSel = reconcileTaskSelection(m.selectedProjectTasks(), m.taskSel)
		m.sessSel = reconcileSelection(m.sessions, m.sessSel)
	case paneTasks:
		m.taskSel = moveTaskSelection(m.selectedProjectTasks(), m.taskSel, delta)
	}
	return m
}

// handleACPKey processes a keystroke while the full-window ACP tab view is open.
// u asks to un-summon the selected tab's helper agent (see unsummon.go).
// alt-j/alt-k (or h/l) switch tabs; esc (or `a`) returns to the normal two-pane
// UI; q and ctrl+c still quit the whole TUI. Cursor keys are unbound. j/k
// scroll the transcript a line, ctrl+f/ctrl+b a page; scrolling up leaves
// follow ("live") mode for inspection mode, and G (or scrolling back to the
// bottom) returns to following the newest output. On a
// conversational tab (the wolf) enter starts composing a message — see
// handleACPComposeKey. x dismisses the selected tab when its session is dead
// (failed to start, errored, or disconnected), removing its session directory.
func (m model) handleACPKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.acpComposing {
		return m.handleACPComposeKey(msg)
	}
	if m.unsummonID != "" {
		return m.handleUnsummonKey(msg)
	}
	m.acpInputErr = ""
	switch msg.String() {
	case "u":
		return m.askUnsummon()
	case "q":
		return m, tea.Quit
	case "esc", "a":
		m.showACP = false
	case "alt+j", "∆", "l":
		// ⌥j / l → next tab, ⌥k / h → previous — same direction as the main
		// screen's ⌥j/⌥k pane switch. "∆"/"˚" are the macOS Option-j/-k glyph
		// fallbacks (see handleNormalKey). Cursor keys unbound.
		m.acp.next()
	case "alt+k", "˚", "h":
		m.acp.prev()
	case "j":
		m.scrollACP(1)
	case "k":
		m.scrollACP(-1)
	case "ctrl+f":
		m.scrollACP(m.acpPage())
	case "ctrl+b":
		m.scrollACP(-m.acpPage())
	case "G":
		if t, ok := m.acp.selected(); ok {
			t.follow()
		}
	case "z":
		m.acpToolsExpanded = !m.acpToolsExpanded
	case "m":
		// Same toggle as the main screen; the mode shows on this view's hint.
		next, cmd := m.toggleMouse()
		nm := next.(model)
		nm.statusMsg = ""
		return nm, cmd
	case "y":
		if t, ok := m.acp.selected(); ok {
			if err := copyToClipboard(acpTranscriptText(t, m.acpToolsExpanded)); err != nil {
				m.acpInputErr = "copy: " + err.Error()
			}
		}
	case "x":
		t, ok := m.acp.selected()
		if !ok {
			break
		}
		if !t.dead() {
			m.acpInputErr = "x only dismisses dead sessions; this one is still " + acpStatusLabel(t.status)
			break
		}
		id := t.id
		if m.acpRemove != nil {
			if err := m.acpRemove(id); err != nil {
				m.acpInputErr = fmt.Sprintf("dismiss %s: %v", id, err)
				break
			}
		}
		m.acp.remove(id)
	case "enter", "i":
		if t, ok := m.acp.selected(); ok && t.interactive {
			m.acpComposing = true
		}
	}
	return m, nil
}

// handleACPComposeKey handles keys while typing a message into a conversational
// tab: everything printable is text, enter sends (and leaves typing mode), esc stops typing (the draft is
// kept), ctrl+u clears it, and alt-j/alt-k still switch tabs. Typing is a
// separate mode so the view's single-letter commands (q, z, h, l, j, k, G) stay
// usable on every other tab and when not composing; while composing those are
// text, so only the ctrl+f/ctrl+b page scroll still moves the transcript.
func (m model) handleACPComposeKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	t, ok := m.acp.selected()
	if !ok || !t.interactive {
		m.acpComposing = false
		return m, nil
	}
	m.acpInputErr = ""
	switch msg.String() {
	case "esc":
		m.acpComposing = false
		return m, nil
	case "alt+j":
		m.acp.next()
		m.acpComposing = false
		return m, nil
	case "alt+k":
		m.acp.prev()
		m.acpComposing = false
		return m, nil
	case "ctrl+f":
		m.scrollACP(m.acpPage())
		return m, nil
	case "ctrl+b":
		m.scrollACP(-m.acpPage())
		return m, nil
	}
	if !t.input.update(msg) {
		return m, nil
	}
	text := t.input.value()
	if text == "" {
		return m, nil
	}
	send := m.acpSend
	if send == nil {
		send = acpInputs.Send
	}
	if err := send(t.id, text); err != nil {
		// Keep the draft so nothing typed is lost; show why it didn't go.
		m.acpInputErr = err.Error()
		return m, nil
	}
	t.input.reset()
	// A sent message returns to normal mode; enter starts the next one.
	m.acpComposing = false
	return m, nil
}

// handleMouse routes a mouse event to its pane. The body is three columns
// side by side — sessions (left, optional), the center column stacking
// projects/tasks, the project detail dashboard (right, optional) — so
// X picks the column first; Y then picks the pane/row within it, via
// handleCenterClick for the center column's own vertical stack.
//
//   - Sessions column (left, optional): focus + select the box under the
//     cursor and immediately attach to it (click-to-attach UX).
//   - Projects pane (center, top): focus + select the card under the cursor.
//   - Tasks pane (center, middle): focus + select the task row under the
//     cursor.
//   - Project detail column (right, optional): focus only; the body is a
//     fixed, read-only summary with nothing to select.
func (m model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	if m.width <= 0 || msg.X < 0 || msg.Y < 0 {
		return m, nil
	}
	// While a pane is maximized the column math below doesn't apply (only
	// one pane is on screen), so click-routing is a no-op — keyboard drives
	// the zoomed pane. `z` or alt-h/alt-j/alt-k/alt-l returns to the grid.
	if m.zoomed {
		return m, nil
	}
	l := m.computeLayout()

	// Horizontal layout (left → right): sessions, center (projects/tasks),
	// the detail dashboard. The bands here mirror View()'s
	// JoinHorizontal exactly so click routing and rendering can't drift.
	centerStart := l.leftW
	rightStart := centerStart + l.centerW

	if l.leftW > 0 && msg.X < centerStart {
		return m.handleSessionsClick(msg.Y, l)
	}
	if l.rightW > 0 && msg.X >= rightStart {
		return m.handleDetailClick()
	}
	return m.handleCenterClick(msg.X-centerStart, msg.Y, l)
}

// handleSessionsClick maps a click at row y (relative to the top of the
// body) to a session box in the left column and, on a hit, focuses the pane,
// selects that session, and attaches to it (click-to-attach).
func (m model) handleSessionsClick(y int, l uiLayout) (tea.Model, tea.Cmd) {
	m.focus = paneSessions
	m.statusMsg = ""
	// The column may be scrolled (centered on the selection), so map the
	// clicked visible box through the same window the renderer used.
	start, end := centerWindow(len(m.sessions), sessionIndex(m.sessions, m.sessSel), sessionBoxMaxRows(l.sessionsH))
	rel := sessionBoxAtY(y, 0, end-start)
	if rel < 0 {
		return m, nil
	}
	m.sessSel = m.sessions[start+rel].ID
	return m.attachSelected()
}

// handleDetailClick focuses the project detail column. The pane is
// read-only — a fixed summary of the selected project, nothing to scroll or
// select — so a click only changes focus.
func (m model) handleDetailClick() (tea.Model, tea.Cmd) {
	m.focus = paneProjectDetail
	m.statusMsg = ""
	return m, nil
}

// handleCenterClick maps a click at (xRel, y) — coordinates relative to the
// center column's own top-left corner — to whichever of Projects or Tasks
// occupies that row of the column's vertical stack.
func (m model) handleCenterClick(xRel, y int, l uiLayout) (tea.Model, tea.Cmd) {
	projectsEnd := l.projectsH
	tasksEnd := projectsEnd + l.tasksH

	if y < projectsEnd {
		innerW := l.centerW - unfocusedBorder.GetHorizontalFrameSize()
		if innerW < 0 {
			innerW = 0
		}
		visible := m.visibleProjects()
		idx := projectCardAtPoint(xRel, y, innerW, len(visible))
		m.focus = paneProjects
		m.lastCenterFocus = paneProjects
		m.statusMsg = ""
		if idx < 0 || idx >= len(visible) {
			return m, nil
		}
		m.projSel = visible[idx].Path
		m.taskSel = reconcileTaskSelection(m.selectedProjectTasks(), m.taskSel)
		m.sessSel = reconcileSelection(m.sessions, m.sessSel)
		return m, nil
	}
	if l.tasksH > 0 && y < tasksEnd {
		m.focus = paneTasks
		m.lastCenterFocus = paneTasks
		m.statusMsg = ""
		tasks := m.selectedProjectTasks()
		// The dependency-graph tree (if the selection's graph has more than
		// one task) sits above the header and eats into the same row budget
		// the table's data rows use — width is irrelevant to how many lines
		// it produces, so 0 is fine here; see taskDepTree and
		// taskTreeMaxLines for why this must match renderTasks' call.
		treeRows := len(taskDepTree(tasks, m.taskSel, "", 0, taskTreeMaxLines(l.tasksH)))
		// The pane may be scrolled (centered on the selection), so map the
		// clicked visible row through the same window the renderer used. y is
		// relative to the center column's top, so shift it down by
		// projectsEnd to make it relative to the tasks pane's own top.
		start, end := centerWindow(len(tasks), taskIndex(tasks, m.taskSel), listMaxRows(l.tasksH)-treeRows)
		if rel := taskRowAtY(y-projectsEnd, 0, end-start, treeRows); rel >= 0 {
			m.taskSel = tasks[start+rel].Path
		}
		return m, nil
	}
	// Click below every pane in the center column (only reachable when the
	// stack doesn't fill the column, or on a stray row the outer Y bounds
	// check let through). Focus projects as a safe default so j/k still does
	// something sensible.
	m.focus = paneProjects
	m.lastCenterFocus = paneProjects
	return m, nil
}

// taskRowAtY maps an absolute y row to a task index using the tasks pane's
// table layout: top border (1) + the dependency-graph tree if one is
// showing (treeRows, see taskDepTree) + column header (1) + one row per
// task. Returns -1 for clicks on the chrome (incl. the tree and header
// rows) or beyond the last task.
func taskRowAtY(y, paneTop, count, treeRows int) int {
	const chromeRows = 2 // top border + column header
	rel := y - paneTop - chromeRows - treeRows
	if rel < 0 || rel >= count {
		return -1
	}
	return rel
}

// attachSelected attaches to the currently selected session row: an ACP
// session opens on its ACP tab; any other session (the --wolf-host wolf) has
// its terminal tab focused via the attacher.
func (m model) attachSelected() (tea.Model, tea.Cmd) {
	if m.attacher == nil {
		m.statusMsg = "attach disabled (no attacher wired)"
		return m, nil
	}
	target, ok := selectedTabName(m.sessions, m.sessSel)
	if !ok {
		m.statusMsg = "no session selected"
		return m, nil
	}
	m.statusMsg = ""
	// An ACP-backed session (planning/task/commit/wolf) has no terminal tab to
	// switch to: its "attach" is the ACP tab view, opened on that session's tab.
	// For the wolf this is how a human watches and types into it.
	if m.acpCh != nil && selectedIsACP(m.sessions, m.sessSel) {
		m.acp.selectID(target)
		m.showACP = true
		return m, nil
	}
	return m, m.attacher.Attach(target)
}

// selectedIsACP reports whether the session row with the given id is ACP-backed
// (it carries a sandbox name — see SessionView.SandboxName — and is not a
// terminal-tab session).
func selectedIsACP(views []SessionView, id string) bool {
	for _, v := range views {
		if v.ID == id {
			return v.SandboxName != "" && !v.Terminal
		}
	}
	return false
}

func selectedTabName(views []SessionView, id string) (string, bool) {
	for _, v := range views {
		if v.ID == id {
			return v.TabName, true
		}
	}
	return "", false
}

// projectCardAtPoint maps a click inside the projects pane to a card index.
// The arithmetic mirrors renderProjectGrid: cards are cardWidth wide with a
// cardGap-column gap between them and cardDisplayRows tall — same shape
// regardless of how full each card's content is, and the same whether or not
// the card is selected.
//
// xRel and yRel are coordinates relative to the inner edge of the projects
// pane (i.e. after subtracting m.sessionsWidth from msg.X). innerWidth is
// the pane's inner content width (after borders).
//
// Returns -1 when the click lands in a gap, above the cards, below the last
// row, or beyond the last card in its row.
func projectCardAtPoint(xRel, yRel, innerWidth, count int) int {
	if count <= 0 || innerWidth <= 0 || xRel < 0 || yRel < 0 {
		return -1
	}
	const (
		paneTopBorder  = 1
		paneLeftBorder = 1
	)
	cardWidth := cardTargetWidth
	if cardWidth > innerWidth {
		cardWidth = innerWidth
	}
	if cardWidth < cardMinWidth {
		cardWidth = innerWidth
	}
	perRow := (innerWidth + cardGap) / (cardWidth + cardGap)
	if perRow < 1 {
		perRow = 1
	}

	// Vertical: skip the projects pane's top border; each card occupies
	// cardDisplayRows.
	yIn := yRel - paneTopBorder
	if yIn < 0 {
		return -1
	}
	row := yIn / cardDisplayRows
	totalRows := (count + perRow - 1) / perRow
	if row >= totalRows {
		return -1
	}

	// Horizontal: skip the pane's left border, then each card occupies
	// cardWidth columns with cardGap columns of gap after.
	xIn := xRel - paneLeftBorder
	if xIn < 0 {
		return -1
	}
	col := -1
	for c := 0; c < perRow; c++ {
		start := c * (cardWidth + cardGap)
		end := start + cardWidth
		if xIn >= start && xIn < end {
			col = c
			break
		}
	}
	if col < 0 {
		return -1 // landed in a gap between cards
	}

	idx := row*perRow + col
	if idx >= count {
		return -1 // last row may have fewer cards than perRow
	}
	return idx
}

// cycleCenterFocus steps focus through the two panes stacked in the center
// column — Projects, Tasks (see computeLayout/splitCenterColumn) — in the
// direction given by delta (+1 for alt-j, -1 for alt-k), wrapping at either
// end. Bound to alt-j/alt-k.
//
// A no-op when focus is on a side column; alt-h/alt-l
// (focusLeftColumn/focusRightColumn/focusCenterColumn) own moving focus onto
// and off of the center column.
func (m model) cycleCenterFocus(delta int) model {
	order := [...]pane{paneProjects, paneTasks}
	idx := -1
	for i, p := range order {
		if p == m.focus {
			idx = i
			break
		}
	}
	if idx < 0 {
		return m
	}
	idx = (idx + delta + len(order)) % len(order)
	m.focus = order[idx]
	m.lastCenterFocus = m.focus
	return m
}

// focusLeftColumn shifts focus onto the sessions column (alt-h), remembering
// the center-column pane to return to (see lastCenterFocus). A no-op when
// the left column is toggled off — alt-h then does nothing rather than
// focusing a pane that isn't on screen.
func (m model) focusLeftColumn() model {
	if !m.leftVisible {
		return m
	}
	if m.focus == paneProjects || m.focus == paneTasks {
		m.lastCenterFocus = m.focus
	}
	m.focus = paneSessions
	m.statusMsg = ""
	return m
}

// focusRightColumn shifts focus onto the project detail column (alt-l),
// remembering the center-column pane to return to. A no-op when the right
// column is toggled off.
func (m model) focusRightColumn() model {
	if !m.rightVisible {
		return m
	}
	if m.focus == paneProjects || m.focus == paneTasks {
		m.lastCenterFocus = m.focus
	}
	m.focus = paneProjectDetail
	m.statusMsg = ""
	return m
}

// focusCenterColumn returns focus to whichever center-column pane was last
// focused there (see lastCenterFocus). Used when alt-h/alt-l moves away from
// the side column that key just put focus on.
func (m model) focusCenterColumn() model {
	m.focus = m.lastCenterFocus
	m.statusMsg = ""
	return m
}

var (
	titleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("212"))
	hintStyle = lipgloss.NewStyle().
			Faint(true)
	paneTitleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("110"))
	// modalBorder is the box style shared by every modal dialog (command
	// picker, new-task, archive confirm). The same accent colour as the
	// focused-pane border tells the user "this is the active thing" without
	// needing a separate visual language.
	modalBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("212")).
			Padding(1, 2)
	focusedBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("212")).
			Padding(0, 1)
	unfocusedBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).
			Padding(0, 1)
	statusReady   = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
	statusWorking = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	statusBlocked = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	// statusDone colors both a project's "idle" status text and (via
	// taskStatusStyle/acptabs.go) unrelated "finished, green" concepts
	// elsewhere — a task reaching success/committed, an ACP session reaching
	// StateCompleted. All three read as "settled, nothing pending" so sharing
	// one color is intentional, not a naming leftover from when this specific
	// var backed a project status literally called "done".
	statusDone    = lipgloss.NewStyle().Foreground(lipgloss.Color("46"))
	statusStopped = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	// statusMerged is the terminal "all PRs landed, ready to :cleanup" state;
	// a distinct purple so it doesn't read as plain idle.
	statusMerged  = lipgloss.NewStyle().Foreground(lipgloss.Color("141"))
	statusRunning = lipgloss.NewStyle().Foreground(lipgloss.Color("82"))
	dimStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	cardNameStyle = lipgloss.NewStyle().Bold(true)
	cardBorder    = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).
			Padding(0, 1)
	// cardSelectedRing highlights the active project card. Uses the same
	// accent colour as focusedBorder so the eye learns one signal for
	// "active thing".
	//
	// It is drawn as a second border *outside* the card's own border rather
	// than recolouring it, so the durable state colour underneath — archive
	// blue, cron green, or the default grey — stays readable while the cursor
	// sits on the card. No padding: the ring hugs the card it wraps.
	cardSelectedRing = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("212"))
	// cardRingSpacer reserves the ring's two columns and two rows on every
	// unselected card so the grid geometry never depends on where the cursor
	// is: moving the selection would otherwise reflow the whole gallery.
	// HiddenBorder draws spaces, so the reservation costs the space without
	// showing anything.
	cardRingSpacer = lipgloss.NewStyle().Border(lipgloss.HiddenBorder())
	// cardArchivedBorder marks a project whose cleanup agent has finished
	// (`archive: true` in the project file), i.e. one that `:archive` will
	// accept. Blue "39" — the same colour as statusReady — reads as calm and
	// finished, and is clearly distinct from both the "212" selection accent
	// and the "240" default border.
	cardArchivedBorder = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("39")).
				Padding(0, 1)
	// cardCronActiveBorder marks a project with a live `cron:` schedule — one
	// whose stop condition hasn't tripped yet, so it still wakes itself up.
	// Green "82" — the same colour as statusRunning, which is what a live
	// schedule amounts to — and distinct from the "39" archive blue, the "212"
	// selection accent and the "240" default border.
	cardCronActiveBorder = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("82")).
				Padding(0, 1)
	// cardWatchingPRBorder marks an idle project still being watched for PR
	// review (project.Project.WatchingPR) — the collapsed status:reviewing
	// case. A different shade of green ("42", a spring green) from
	// cardCronActiveBorder's "82" so the two "this project wakes itself up
	// for something" cases read as related but distinguishable at a glance.
	cardWatchingPRBorder = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("42")).
				Padding(0, 1)
	sessionRowSelectedStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("212")).
				Background(lipgloss.Color("236"))
	// taskRowRelatedStyle marks a Tasks-pane row connected to the selected
	// task by a depends_on edge (either direction) — see relatedTaskNames.
	// Blue "110", the same hue as paneTitleStyle, reads as "structurally
	// related" rather than an alert or the selection itself, so it doesn't
	// collide with the selection-pink or any status colour.
	taskRowRelatedStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("110"))
	// sessionRowInteractiveStyle marks a row whose agent kind waits for a
	// human (project / wolf). Yellow is chosen so it doesn't collide with
	// the selection-pink or any of the status colours, and so it reads as
	// "your attention is needed" at a glance.
	sessionRowInteractiveStyle = lipgloss.NewStyle().
					Bold(true).
					Foreground(lipgloss.Color("220"))
	statusErrStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("196"))
)

// Marker glyphs for the sessions pane. The selected row gets a filled marker;
// other rows get whitespace of the same width so the agent-name column stays
// aligned regardless of which row is selected.
const (
	sessionMarkerSelected = "▶ "
	sessionMarkerIdle     = "  "
	// interactiveBadge is appended to the agent name on rows whose kind
	// waits for a human. Single-column glyph so the alignment of
	// surrounding columns stays consistent.
	interactiveBadge = " ◆"
)

// Card sizing. Width is a target; the layout falls back to a single-column
// stack when the projects pane is too narrow to fit a card at this size.
// cardDisplayRows is the rendered height of a card: selection ring + top
// border + name + status + breakdown + extra (cron schedule or watched-PR
// links, blank if neither applies) + bottom border + ring = 8 rows. Every
// card carries the ring's two rows and the extra line, drawn or reserved (see
// cardRingSpacer and renderProjectCardExtra), so this height is the same for
// every card regardless of selection or content. The grid uses it to decide
// how many full card rows fit in the projects pane.
const (
	cardTargetWidth = 30
	cardMinWidth    = 20
	cardGap         = 1
	cardDisplayRows = 8
)

func (m model) borderStyle(p pane) lipgloss.Style {
	if m.focus == p {
		return focusedBorder
	}
	return unfocusedBorder
}

func renderStatus(s string) string {
	switch s {
	case "ready":
		return statusReady.Render(s)
	case "working":
		return statusWorking.Render(s)
	case "blocked":
		return statusBlocked.Render(s)
	case "idle":
		return statusDone.Render(s)
	case "stopped":
		return statusStopped.Render(s)
	case "merged":
		return statusMerged.Render(s)
	default:
		return s
	}
}

// renderSessions draws the sessions column: one bordered box per session,
// stacked vertically. Each box lays its fields out on their own line (see
// renderSessionBox) rather than as table columns, so a session's project,
// task, status, age, and sandbox are all fully readable regardless of how
// long any one of them is.
func (m model) renderSessions(width, height int) string {
	// lipgloss.Width/Height(N) set the *content+padding* size; borders are
	// added outside. Caller passes the total cols/rows we want the pane to
	// occupy, so we subtract the border size before handing dimensions to
	// Width()/Height(). Without the Width adjustment the pane overflows by
	// 2 cols on the right, which clips the rightmost border off the screen
	// once the columns are joined horizontally.
	bs := m.borderStyle(paneSessions)
	base := bs.Width(width - bs.GetHorizontalBorderSize())
	innerHeight := height - base.GetVerticalFrameSize()
	if innerHeight < 0 {
		innerHeight = 0
	}
	// MaxWidth is a hard cap lipgloss applies after the border so a long
	// line can't push the pane past the terminal edge. Vertical overflow is
	// handled by clamping the content lines below (clipping after the
	// border would erase the bottom border).
	style := base.Height(innerHeight).MaxWidth(width)
	innerWidth := width - style.GetHorizontalFrameSize()
	if innerWidth < 0 {
		innerWidth = 0
	}

	if !m.sessLoaded {
		return style.Render(clampLines(dimStyle.Render("(loading…)"), innerHeight))
	}
	if len(m.sessions) == 0 {
		return style.Render(clampLines(dimStyle.Render("(none)"), innerHeight))
	}

	// Scroll the window so the selected box stays centered when the list
	// outgrows the column, rather than clipping to the first maxBoxes and
	// hiding a selection below it.
	now := time.Now()
	maxBoxes := sessionBoxMaxRows(height)
	start, end := centerWindow(len(m.sessions), sessionIndex(m.sessions, m.sessSel), maxBoxes)
	boxes := make([]string, 0, end-start)
	for _, s := range m.sessions[start:end] {
		boxes = append(boxes, renderSessionBox(s, innerWidth, now, s.ID == m.sessSel))
	}
	body := lipgloss.JoinVertical(lipgloss.Left, boxes...)
	return style.Render(clampLines(body, innerHeight))
}

var (
	sessionBoxBorder = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("240")).
				Padding(0, 1)
	sessionBoxSelectedBorder = lipgloss.NewStyle().
					Border(lipgloss.RoundedBorder()).
					BorderForeground(lipgloss.Color("212")).
					Padding(0, 1)
)

// sessionBoxLabelWidth is the width of the longest field label ("sandbox:"),
// so every box's label column lines up regardless of which field it is.
const sessionBoxLabelWidth = 8

// sessionBoxContentRows is the header line (marker + agent, with the
// interactive badge) plus one label:value line per field in sessionBoxFields
// (project, task, status+age, sandbox, harness, model, mounts, mcps,
// dynamic). Every box renders every row — empty values show an em-dash — so
// the height is fixed and sessionBoxAtY can hit-test by simple division.
// sessionBoxHeight adds the box's own top+bottom border on top of that,
// mirroring cardDisplayRows for project cards.
const (
	sessionBoxContentRows = 10
	sessionBoxHeight      = sessionBoxContentRows + paneChromeRows
)

// renderSessionBox draws one session as a bordered box with its fields
// stacked vertically instead of as table columns, so each field gets a full
// line rather than competing for space with five others. The border itself
// carries the selection state (pink accent vs. dim grey), matching the
// project-card convention; the header line additionally gets the accent
// background on selection so the marker+agent name still stands out even
// where the border is hard to see (e.g. copy-pasted terminal output).
func renderSessionBox(s SessionView, width int, now time.Time, selected bool) string {
	border := sessionBoxBorder
	if selected {
		border = sessionBoxSelectedBorder
	}
	style := border.Width(width - border.GetHorizontalBorderSize())
	inner := width - style.GetHorizontalFrameSize()
	if inner < 1 {
		inner = 1
	}

	marker := sessionMarkerIdle
	if selected {
		marker = sessionMarkerSelected
	}
	header := truncate(marker+sessionAgentLabel(s), inner)
	switch {
	case selected:
		header = sessionRowSelectedStyle.Render(padToWidth(header, inner))
	case s.Interactive:
		header = sessionRowInteractiveStyle.Render(header)
	}

	lines := []string{header}
	for _, f := range sessionBoxFields(s, now) {
		// Truncate before styling so the byte-slicing in truncate never
		// tears an ANSI escape sequence.
		value := truncate(f.value, inner-sessionBoxLabelWidth)
		if f.label == "status" && !selected {
			value = sessionStatusStyle(s.Status).Render(value)
		}
		lines = append(lines, padCell(f.label+":", sessionBoxLabelWidth)+value)
	}
	return style.Render(strings.Join(lines, "\n"))
}

// sessionBoxField is one label:value row of a session box.
type sessionBoxField struct{ label, value string }

// sessionBoxFields lists a session box's label:value rows, in display order.
// The age rides on the status row rather than getting its own line, which
// keeps the box from growing a row for every field the sandbox config added.
// Its length must equal sessionBoxContentRows-1 (the header is the other row).
func sessionBoxFields(s SessionView, now time.Time) []sessionBoxField {
	return []sessionBoxField{
		{"project", s.Project},
		{"task", s.TaskName},
		{"status", sessionStatusText(s) + " · " + sessionAge(s.StartedAt, now)},
		{"sandbox", sessionSandboxLabel(s)},
		{"harness", orDash(sessionHarnessLabel(s.Harness))},
		{"model", orDash(s.Model)},
		{"mounts", orDash(sessionMountsLabel(s.Mounts))},
		{"mcps", orDash(strings.Join(s.MCPs, ", "))},
		{"dynamic", sessionDynamicLabel(s)},
	}
}

// orDash returns v, or an em-dash when v is empty, so unset fields on
// non-sandboxed sessions read as "not applicable" rather than a blank gap.
func orDash(v string) string {
	if v == "" {
		return "—"
	}
	return v
}

// sessionHarnessLabel abbreviates a harness template image to its last path
// segment ("slimslenderslacks/claude-code-acp:0.90.0" -> "claude-code-acp:0.90.0"):
// the registry/org prefix is the same for every session and would eat the
// narrow column before the part that tells harnesses apart.
func sessionHarnessLabel(h string) string {
	if i := strings.LastIndex(h, "/"); i >= 0 {
		return h[i+1:]
	}
	return h
}

// sessionMountsLabel renders mounted host paths as comma-joined base names,
// keeping a read-only mount's ":ro" suffix so it stays distinguishable.
func sessionMountsLabel(mounts []string) string {
	names := make([]string, 0, len(mounts))
	for _, m := range mounts {
		suffix := ""
		if strings.HasSuffix(m, ":ro") {
			m, suffix = strings.TrimSuffix(m, ":ro"), ":ro"
		}
		names = append(names, filepath.Base(m)+suffix)
	}
	return strings.Join(names, ", ")
}

// sessionDynamicLabel is the dynamic-MCP field's text: on/off for a session
// that runs in a sandbox (and so has an MCP gateway), else an em-dash.
func sessionDynamicLabel(s SessionView) string {
	switch {
	case s.MCPDynamic:
		return "on"
	case s.Terminal: // the gateway's mode is not tracked for tab sessions
		return "—"
	case s.SandboxName != "" || s.Harness != "":
		return "off"
	default:
		return "—"
	}
}

// sessionBoxMaxRows returns how many session boxes fit within a left column
// of the given total height (border-inclusive), floored at 0.
func sessionBoxMaxRows(height int) int {
	if inner := height - paneChromeRows; inner > 0 {
		return inner / sessionBoxHeight
	}
	return 0
}

// sessionBoxAtY maps an absolute y row to a session-box index within the
// left column. paneStartY is the absolute y of the column's top border, so
// this works no matter where the column sits. Inside the column: top
// border(1), then one sessionBoxHeight-row band per box — each box draws its
// own border, so there's no separate header chrome to skip (unlike the old
// table's column-header row).
func sessionBoxAtY(y, paneStartY, count int) int {
	if count <= 0 {
		return -1
	}
	rel := y - paneStartY - 1
	if rel < 0 {
		return -1
	}
	idx := rel / sessionBoxHeight
	if idx >= count {
		return -1
	}
	return idx
}

// sessionAgentLabel is the session box's header text: the agent kind plus
// the interactive badge on kinds that wait for a human.
func sessionAgentLabel(s SessionView) string {
	if s.Interactive {
		return s.AgentName + interactiveBadge
	}
	return s.AgentName
}

// sessionStatusText is the status field's text: the glyph plus the raw
// status.
func sessionStatusText(s SessionView) string {
	return sessionStatusGlyph(s.Status) + " " + s.Status
}

// sessionSandboxLabel is the sandbox field's text: the sandbox name, or an
// em-dash for the kinds that don't run in an ACP sandbox.
func sessionSandboxLabel(s SessionView) string {
	if s.SandboxName == "" {
		return "—"
	}
	return s.SandboxName
}

// sessionAge renders how long a session has been running as a compact relative
// duration: 45s, 4m, 1h02m, 2d05h. Zero StartedAt (unknown) renders an em-dash.
func sessionAge(started, now time.Time) string {
	if started.IsZero() {
		return "—"
	}
	d := now.Sub(started)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// padToWidth right-pads s with spaces so it reaches width display columns.
// Used so background-coloured selection rows extend across the whole inner
// pane width — without this the highlight would stop at the last printable
// character.
func padToWidth(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

// listPaneChromeRows is the non-data height of the row-list panes (Tasks,
// Agent Sessions): top + bottom border and the column header. maxRows of data
// = paneHeight - listPaneChromeRows. Both the renderers and the mouse
// click-router derive the visible window from it, so they must agree; keeping
// the count here is what keeps them in lockstep.
const listPaneChromeRows = 3

// listMaxRows is how many data rows fit in a row-list pane of the given total
// height, floored at 0.
func listMaxRows(paneHeight int) int {
	if r := paneHeight - listPaneChromeRows; r > 0 {
		return r
	}
	return 0
}

// centerWindow returns the [start, end) slice of a list of n items to show in a
// viewport of maxRows rows, scrolled so the selected index sits as near the
// vertical center as the list bounds allow. When everything fits (n <= maxRows)
// it returns the whole list; a sel of -1 (no selection) pins to the top. This
// is what makes a long Tasks/Sessions list follow the selection — and keep it
// centered — instead of clipping to the first maxRows and losing it off-screen.
func centerWindow(n, sel, maxRows int) (start, end int) {
	if maxRows <= 0 || n <= 0 {
		return 0, 0
	}
	if n <= maxRows {
		return 0, n
	}
	if sel < 0 {
		sel = 0
	}
	start = sel - maxRows/2
	if start < 0 {
		start = 0
	}
	if max := n - maxRows; start > max {
		start = max
	}
	return start, start + maxRows
}

// taskIndex / sessionIndex return the position of the selected item in its
// list, or -1 when the selection is absent.
func taskIndex(tasks []TaskView, path string) int {
	for i := range tasks {
		if tasks[i].Path == path {
			return i
		}
	}
	return -1
}

func sessionIndex(views []SessionView, id string) int {
	for i := range views {
		if views[i].ID == id {
			return i
		}
	}
	return -1
}

// clampLines returns s truncated to at most max lines. Used by the pane
// renderers to keep content from overflowing the box vertically — clipping
// before the border is applied keeps the bottom border intact, unlike
// lipgloss's MaxHeight which clips after the border and would erase it.
func clampLines(s string, max int) string {
	if max <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= max {
		return s
	}
	return strings.Join(lines[:max], "\n")
}

// sessionStatusGlyph returns a compact symbol that pairs with the status
// label. It mirrors the colored dots used by terminal status lines so the
// pane reads at a glance.
func sessionStatusGlyph(status string) string {
	switch status {
	case "running":
		return "●"
	default:
		return "○"
	}
}

func sessionStatusStyle(status string) lipgloss.Style {
	switch status {
	case "running":
		return statusRunning
	default:
		return dimStyle
	}
}

func (m model) renderProjects(width, height int) string {
	bs := m.borderStyle(paneProjects)
	base := bs.Width(width - bs.GetHorizontalBorderSize())
	innerHeight := height - base.GetVerticalFrameSize()
	if innerHeight < 0 {
		innerHeight = 0
	}
	style := base.Height(innerHeight).MaxWidth(width)
	innerWidth := width - style.GetHorizontalFrameSize()
	if innerWidth < 0 {
		innerWidth = 0
	}

	var b strings.Builder
	if !m.loaded {
		b.WriteString(dimStyle.Render("(loading…)"))
		return style.Render(clampLines(b.String(), innerHeight))
	}
	visible := m.visibleProjects()
	if len(visible) == 0 {
		// An empty pane that's empty only because everything in it is hidden
		// would read as "all my work streams are gone", so say so and name the
		// key that brings them back.
		msg := "(none)"
		if n := hiddenProjectCount(m.projects); n > 0 {
			msg = fmt.Sprintf("(none visible — %d hidden; tp to show)", n)
		}
		b.WriteString(dimStyle.Render(msg))
		return style.Render(clampLines(b.String(), innerHeight))
	}

	// Cards have the full inner height to play with.
	cardsBudget := innerHeight
	if cardsBudget < 0 {
		cardsBudget = 0
	}
	b.WriteString(renderProjectGrid(visible, m.projSel, innerWidth, cardsBudget))
	return style.Render(clampLines(b.String(), innerHeight))
}

// renderProjectGrid lays project cards out left-to-right, wrapping to a new
// row whenever the next card wouldn't fit in innerWidth. Cards shrink to the
// available width when the pane can't hold one at the target width. The card
// matching selPath gets the highlighted-border treatment.
//
// rowBudget is the number of terminal rows available for cards (i.e. the
// projects pane's inner height). The grid renders only the card rows that fit
// entirely — a partial card with a missing bottom border looks broken, so we
// drop the row instead.
func renderProjectGrid(views []ProjectView, selPath string, innerWidth, rowBudget int) string {
	if innerWidth <= 0 || len(views) == 0 || rowBudget < cardDisplayRows {
		return ""
	}

	cardWidth := cardTargetWidth
	if cardWidth > innerWidth {
		cardWidth = innerWidth
	}
	if cardWidth < cardMinWidth {
		cardWidth = innerWidth
	}

	perRow := (innerWidth + cardGap) / (cardWidth + cardGap)
	if perRow < 1 {
		perRow = 1
	}

	// Cap the number of cards to the row budget: only whole card rows fit.
	maxCardRowsTotal := rowBudget / cardDisplayRows
	if maxViews := maxCardRowsTotal * perRow; len(views) > maxViews {
		views = views[:maxViews]
	}

	var rows []string
	for i := 0; i < len(views); i += perRow {
		end := i + perRow
		if end > len(views) {
			end = len(views)
		}
		cards := make([]string, 0, end-i)
		for j := i; j < end; j++ {
			cards = append(cards, renderProjectCard(views[j], cardWidth, views[j].Path == selPath))
		}
		if cardGap > 0 && len(cards) > 1 {
			joined := make([]string, 0, len(cards)*2-1)
			gap := strings.Repeat(" ", cardGap)
			for k, c := range cards {
				if k > 0 {
					joined = append(joined, gap)
				}
				joined = append(joined, c)
			}
			rows = append(rows, lipgloss.JoinHorizontal(lipgloss.Top, joined...))
		} else {
			rows = append(rows, lipgloss.JoinHorizontal(lipgloss.Top, cards...))
		}
	}
	return lipgloss.JoinVertical(lipgloss.Left, rows...)
}

// projectCardBorder picks the card's own border style, which encodes durable
// project state only: archive > cron-active > default. Selection is not in the
// running — it is drawn as a separate ring outside this border (see
// projectCardRing), so the cursor no longer hides the state colour underneath.
//
// Archive sits above cron-active because the blue border is what tells a human
// `:archive` will now be accepted, and a cleaned-up project is effectively
// finished even if a schedule is still registered against it.
//
// Split out from renderProjectCard so tests can assert the choice: lipgloss
// strips colour without a TTY, so rendered output can't be compared.
func projectCardBorder(v ProjectView) lipgloss.Style {
	switch {
	case v.Archive:
		return cardArchivedBorder
	case v.WatchingPR:
		return cardWatchingPRBorder
	case v.CronActive:
		return cardCronActiveBorder
	default:
		return cardBorder
	}
}

// projectCardRing picks the outer ring: the accent border on the selected card,
// and an invisible same-size spacer on every other one so all cards occupy an
// identical box.
func projectCardRing(selected bool) lipgloss.Style {
	if selected {
		return cardSelectedRing
	}
	return cardRingSpacer
}

// renderProjectCard draws one card wrapped in its selection ring. width is the
// total display width of the result, ring included, so the ring's two columns
// come out of the card's own budget — every card is the same size on screen
// whether or not it holds the cursor.
func renderProjectCard(v ProjectView, width int, selected bool) string {
	ring := projectCardRing(selected)
	bodyWidth := width - ring.GetHorizontalBorderSize()
	if bodyWidth < 1 {
		bodyWidth = 1
	}
	return ring.Render(renderProjectCardBody(v, bodyWidth))
}

// renderProjectCardBody draws the card itself — state border and contents — at
// exactly width columns.
func renderProjectCardBody(v ProjectView, width int) string {
	border := projectCardBorder(v)
	// width is the desired display width on screen; lipgloss .Width(N) sets
	// the content+padding size and adds borders outside, so subtract the
	// border size before handing it over. Skipping this fragments the
	// rounded border into two lines when cardWidth ≈ inner pane width.
	style := border.Width(width - border.GetHorizontalBorderSize())
	inner := width - style.GetHorizontalFrameSize()
	if inner < 1 {
		inner = 1
	}

	// A hidden work stream only ever reaches here with the `tp` toggle on, so
	// the marker doesn't need to know about the toggle: any hidden card on
	// screen is one the user asked to see, and the glyph is what tells it
	// apart from the streams that are always there.
	label := v.Name
	if v.Hidden {
		label = "⊘ " + label
	}
	name := cardNameStyle.Render(truncate(label, inner))

	// A project whose project.yaml failed to parse gets an error card instead
	// of a normal status/branch/task line: a red badge plus the parse message,
	// so it stays visible and the user can select it to see the error and go
	// fix the file directly.
	if v.LoadErr != "" {
		badge := statusErrStyle.Render(truncate("⚠ parse error", inner))
		detail := dimStyle.Render(truncate(v.LoadErr, inner))
		return style.Render(name + "\n" + badge + "\n" + detail)
	}

	statusLine := renderStatus(string(v.Status))
	if v.Branch != "" {
		branchTxt := dimStyle.Render(v.Branch)
		statusLine = truncate(statusLine+"  "+branchTxt, inner)
	}
	breakdown := renderTaskBreakdown(v.TaskCounts, inner)
	// extra may contain a PR short link's OSC 8 hyperlink escape (see
	// prShortLinks): unlike truncate, ansi.Truncate won't cut mid-escape and
	// leave the terminal thinking a hyperlink is still open.
	extra := dimStyle.Render(ansi.Truncate(renderProjectCardExtra(v), inner, "…"))

	body := name + "\n" + statusLine + "\n" + breakdown + "\n" + extra
	return style.Render(body)
}

// renderProjectCardExtra is the card's fourth content line: the watched PRs'
// short links when the project is idle-and-watching (see
// ProjectView.WatchingPR), else the cron schedule when one is live, else
// blank. Every card reserves this line (blank if neither applies) so the
// grid's per-card height stays uniform — see cardDisplayRows.
//
// Priority when both could apply (a recurring project also watching a PR):
// the PR watch is shown. It's the more transient, attention-worthy of the
// two — a live review conversation — versus a cron schedule, which is
// steady-state background behavior the border color alone already conveys.
func renderProjectCardExtra(v ProjectView) string {
	if v.WatchingPR {
		return prShortLinks(v.PullRequests)
	}
	if v.CronActive {
		return "cron: " + v.Cron
	}
	return ""
}

// prShortLinks renders a project's still-open pull requests as compact
// "org/name#123" references, comma-separated, each wrapped as a clickable
// terminal hyperlink (see hyperlink). Resolved (merged/closed) entries are
// omitted — once every entry is resolved WatchingPR is false and this is
// never called for it anyway, but a project can have several PRs (one per
// repo) where only some remain open.
func prShortLinks(prs []project.PullRequest) string {
	var parts []string
	for _, pr := range openPullRequests(prs) {
		label := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
		parts = append(parts, hyperlink(prURL(pr), label))
	}
	return strings.Join(parts, ", ")
}

// openPullRequests filters prs down to entries that aren't yet resolved
// (merged/closed) — the ones still worth showing a link for.
func openPullRequests(prs []project.PullRequest) []project.PullRequest {
	var open []project.PullRequest
	for _, pr := range prs {
		if pr.State == "merged" || pr.State == "closed" {
			continue
		}
		open = append(open, pr)
	}
	return open
}

// prURL resolves the URL a PR short link should open: the URL the review
// agent recorded when it captured the PR (see review.tmpl), or, failing
// that, the canonical GitHub URL built from repo ("org/name") and number.
func prURL(pr project.PullRequest) string {
	if pr.URL != "" {
		return pr.URL
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.Number)
}

// hyperlink wraps label in an OSC 8 terminal hyperlink escape sequence so
// terminals that support it (Ghostty, iTerm2, Kitty, WezTerm, Windows Terminal,
// ...) render label as clickable, opening url. Terminals
// that don't recognize OSC 8 simply show label — the escapes carry no
// glyphs of their own, so there's no unsupported-terminal fallback to write.
func hyperlink(url, label string) string {
	return ansi.SetHyperlink(url) + label + ansi.ResetHyperlink()
}

// renderTaskBreakdown renders the per-state task counts in a compact form.
// Done counts committed tasks only. A task at success is queued (Q) for the
// commit agent to integrate it onto the shared branch: with a commit queue that
// can take minutes, and counting it as done would hide the backlog.
func renderTaskBreakdown(counts map[task.Status]int, width int) string {
	if len(counts) == 0 {
		return dimStyle.Render(truncate("no tasks", width))
	}
	ready := counts[task.StatusReady]
	running := counts[task.StatusRunning]
	blocked := counts[task.StatusBlocked]
	queued := counts[task.StatusSuccess]
	done := counts[task.StatusCommitted]
	failed := counts[task.StatusFailed]
	line := fmt.Sprintf("R:%d W:%d Q:%d B:%d D:%d F:%d",
		ready, running, queued, blocked, done, failed)
	return dimStyle.Render(truncate(line, width))
}

// withIntegrating returns views with each project's Integrating set from the
// live sessions: the task of the project's running commit agent. The slice is
// copied, never written in place, because WatchProjects keeps the one it sent
// to compare the next scan against.
func withIntegrating(views []ProjectView, sessions []SessionView) []ProjectView {
	if len(views) == 0 {
		return views
	}
	byPath := map[string]string{}
	for _, s := range sessions {
		if s.AgentName != "commit" || s.TaskName == "" {
			continue
		}
		path := s.ID
		if i := strings.LastIndexByte(path, '#'); i >= 0 {
			path = path[:i]
		}
		byPath[path] = s.TaskName
	}
	out := make([]ProjectView, len(views))
	copy(out, views)
	for i := range out {
		out[i].Integrating = byPath[out[i].Path]
	}
	return out
}

// truncate clips s to width display columns. Width 0 returns empty.
func truncate(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= width {
		return s
	}
	if width <= 1 {
		return "…"
	}
	for i := len(s); i > 0; i-- {
		candidate := s[:i] + "…"
		if lipgloss.Width(candidate) <= width {
			return candidate
		}
	}
	return "…"
}

// projectsMinHeight is the floor for the projects pane when the body height
// is large enough to split. Sized so exactly one row of cards fits cleanly:
// the pane's two border rows plus one card. Derived rather than written out so
// it can't drift when a card changes height.
const projectsMinHeight = paneChromeRows + cardDisplayRows

// tasksMinHeight is the floor for the tasks pane stacked below projects in
// the center column. 4 rows = top border + column header + 1 task row +
// bottom border. Below this the table can't show even one task underneath
// the column headers, and splitCenterColumn drops the pane entirely,
// falling back to projects alone.
const tasksMinHeight = 4

// yamlMinHeight is the floor for the project detail pane — the right
// column's own single pane ("tr"). 3 rows = top border + 1 content line +
// bottom border. Below this the column is dropped entirely rather than
// rendered unusably short; it also doubles as rightColumnMinHeight below.
const yamlMinHeight = 3

// leftColumnWidth is the target width for the sessions column (left, "tl")
// when its toggle is on. The detail column (right, "tr") has no fixed
// target width of its own — it's sized to half the current terminal width,
// computed live in computeLayout, so it stays proportional as the terminal
// resizes. minCenterWidth is the floor the center column (projects + tasks)
// must keep; a column is dropped for this render — independent of its own
// toggle state — when giving it its width would starve the center column
// below that floor, so it reappears automatically once the terminal widens
// again.
const (
	leftColumnWidth = 34
	minCenterWidth  = 24
)

// leftColumnMinHeight / rightColumnMinHeight are the height floors below
// which a column is dropped entirely rather than rendered unusably short:
// enough for the sessions column to show one full session box, or for the
// detail pane to show its border plus one content line.
const (
	leftColumnMinHeight  = paneChromeRows + sessionBoxHeight
	rightColumnMinHeight = yamlMinHeight
)

// uiLayout caches the computed dimensions of every pane for a given window
// size. View() and handleMouse() both use it so the rendering and the
// click-routing math stay in lockstep.
//
// The body is three columns side by side: an optional left column (sessions,
// "tl"), a center column stacking projects above tasks, and an optional right column holding the project detail dashboard
// ("tr"), sized to half the terminal's current width. leftW/rightW are 0
// when the corresponding column is toggled off or the terminal is too
// narrow to give it room without starving the center column; tasksH is 0
// when the terminal is too short to fit them. bodyH is the full body
// height (window height minus the footer) shared by all three columns —
// left/right are sized to it directly, while the center column further
// divides it into projectsH/tasksH via splitCenterColumn. The footer
// spans the full width (bodyW) below the body.
type uiLayout struct {
	bodyW, bodyH                        int
	leftW, centerW, rightW              int
	projectsH, tasksH, sessionsH, yamlH int
}

func (m model) computeLayout() uiLayout {
	bodyW := m.width
	const footerH = 1

	bodyH := m.height - footerH
	if bodyH < 1 {
		bodyH = 1
	}

	leftW := 0
	if m.leftVisible && bodyH >= leftColumnMinHeight && bodyW-leftColumnWidth >= minCenterWidth {
		leftW = leftColumnWidth
	}
	rightW := 0
	if m.rightVisible && bodyH >= rightColumnMinHeight {
		// The detail column is half the terminal's current width rather than
		// a fixed constant (see leftColumnWidth's doc comment above), so it's
		// recomputed here every render instead of being a package-level
		// const like leftColumnWidth.
		candidate := bodyW / 2
		if bodyW-leftW-candidate >= minCenterWidth {
			rightW = candidate
		}
	}
	centerW := bodyW - leftW - rightW
	if centerW < 0 {
		centerW = 0
	}

	// Sized off the cards actually drawn, not the whole scan — hidden work
	// streams take no rows, so they must not claim any of the column's height.
	projH, tasksH := splitCenterColumn(bodyH, centerW, len(m.visibleProjects()))

	leftH, yamlH := 0, 0
	if leftW > 0 {
		leftH = bodyH
	}
	if rightW > 0 {
		yamlH = bodyH
	}

	return uiLayout{
		bodyW:     bodyW,
		bodyH:     bodyH,
		leftW:     leftW,
		centerW:   centerW,
		rightW:    rightW,
		projectsH: projH,
		tasksH:    tasksH,
		sessionsH: leftH,
		yamlH:     yamlH,
	}
}

// splitCenterColumn divides the center column's bodyH rows between projects
// (top) and tasks (bottom).
//
// Sizing strategy: projects always gets at least projectsMinHeight, growing
// to whatever height it needs to render every card without truncation (see
// desiredProjectsHeight); tasks gets everything left, down to its own
// minimum. When there isn't room for both at their minimums, tasks is dropped
// and projects takes the whole column.
//
// All clamps prefer fitting within bodyH over hitting the per-pane minimums
// so the center column's stack never overflows past bodyH.
func splitCenterColumn(bodyH, centerW, projCount int) (proj, tasks int) {
	if bodyH <= 0 {
		return 0, 0
	}
	desired := desiredProjectsHeight(centerW, projCount)
	if desired < projectsMinHeight {
		desired = projectsMinHeight
	}

	if bodyH >= projectsMinHeight+tasksMinHeight {
		maxProj := bodyH - tasksMinHeight
		proj = desired
		if proj > maxProj {
			proj = maxProj
		}
		if proj < projectsMinHeight {
			proj = projectsMinHeight
		}
		return proj, bodyH - proj
	}
	// Not enough room for the tasks pane; projects takes everything.
	return bodyH, 0
}

// desiredProjectsHeight returns the row count the projects pane would need
// to render every project card without truncation, given the pane's outer
// width and the number of projects. The math mirrors renderProjectGrid's
// own layout so a pane sized this tall holds the same grid the renderer
// would draw at bodyH ≫ enough.
//
// Returns projectsMinHeight when projW or projCount is too small to compute
// a meaningful answer — the caller still floors at projectsMinHeight, but
// returning it directly here avoids a divide-by-zero in the per-row math.
func desiredProjectsHeight(projW, projCount int) int {
	if projCount <= 0 || projW <= 0 {
		return projectsMinHeight
	}
	innerWidth := projW - unfocusedBorder.GetHorizontalFrameSize()
	if innerWidth < 1 {
		return projectsMinHeight
	}
	cardWidth := cardTargetWidth
	if cardWidth > innerWidth {
		cardWidth = innerWidth
	}
	if cardWidth < cardMinWidth {
		cardWidth = innerWidth
	}
	perRow := (innerWidth + cardGap) / (cardWidth + cardGap)
	if perRow < 1 {
		perRow = 1
	}
	totalRows := (projCount + perRow - 1) / perRow
	// Pane chrome: top border + bottom border = 2 rows. Each card row is
	// cardDisplayRows tall.
	return paneChromeRows + totalRows*cardDisplayRows
}

// paneChromeRows is the non-content height every pane carries: the two border
// rows. Used by sizing math that needs to ask "how many rows does N rows of
// content cost?".
const paneChromeRows = 2

// Minimum terminal dimensions below which we don't try to lay out the full
// UI — the panes' borders and a single row of content can't fit, so we show
// a one-line "terminal too small" message instead of a garbled grid.
const (
	minTerminalWidth  = 24
	minTerminalHeight = 6
)

func (m model) View() string {
	if m.width == 0 || m.height == 0 {
		return "starting orch tui…"
	}
	if m.width < minTerminalWidth || m.height < minTerminalHeight {
		return fmt.Sprintf("terminal too small (need ≥ %d×%d)", minTerminalWidth, minTerminalHeight)
	}

	// Modal mode replaces the entire screen with the centered dialog.
	// Bubbletea has no native overlay primitive, so blanking the body is
	// the simplest reliable approach — the user dismisses the modal with
	// esc/enter and the regular UI returns intact.
	if m.mode == modeCommandPicker {
		return m.renderCommandPickerModal()
	}
	if m.mode == modeConfirmArchive {
		return m.renderConfirmArchiveModal()
	}
	if m.mode == modeConfirmDeleteAgent {
		return m.renderConfirmDeleteModal()
	}
	if m.mode == modeInbox {
		return m.renderInboxView()
	}

	// The ACP tab view takes over the whole window when open.
	if m.showACP {
		return m.renderACPView()
	}

	footer := m.renderFooter()

	// Maximized: the focused pane fills the whole region above the footer.
	if m.zoomed {
		const footerH = 1
		zoomH := m.height - footerH
		if zoomH < 1 {
			zoomH = 1
		}
		pane := m.renderFocusedPane(m.width, zoomH)
		return lipgloss.JoinVertical(lipgloss.Left, pane, footer)
	}

	l := m.computeLayout()

	centerPanes := []string{m.renderProjects(l.centerW, l.projectsH)}
	if l.tasksH > 0 {
		centerPanes = append(centerPanes, m.renderTasks(l.centerW, l.tasksH))
	}
	center := lipgloss.JoinVertical(lipgloss.Left, centerPanes...)

	var columns []string
	if l.leftW > 0 {
		columns = append(columns, m.renderSessions(l.leftW, l.sessionsH))
	}
	columns = append(columns, center)
	if l.rightW > 0 {
		columns = append(columns, m.renderProjectDetail(l.rightW, l.yamlH))
	}
	body := lipgloss.JoinHorizontal(lipgloss.Top, columns...)

	return lipgloss.JoinVertical(lipgloss.Left, body, footer)
}

// renderFocusedPane draws whichever pane currently has focus at the given
// size. Used by the maximized (`z`) layout, where a single pane fills the body.
// Each pane's own renderer handles its borders and internal chrome, so it fills
// the height it's given exactly as it would in the normal stack.
func (m model) renderFocusedPane(width, height int) string {
	switch m.focus {
	case paneTasks:
		return m.renderTasks(width, height)
	case paneProjectDetail:
		return m.renderProjectDetail(width, height)
	case paneSessions:
		return m.renderSessions(width, height)
	default: // paneProjects
		return m.renderProjects(width, height)
	}
}

// renderTasks draws the per-project task list pane as a table: one header
// row plus one row per task with columns name | model | mcps | rules |
// status. The list is bound to whichever project projSel currently points
// at; switching project swaps the content. When the selected task's
// dependency graph has more than one member, a tree of that graph (see
// taskDepTree) is drawn above the header.
//
// The row matching taskSel gets the highlighted treatment (same pink accent
// used by the session row selection) so the user can see which task is
// currently selected. The Tasks pane uses the focused border when
// m.focus == paneTasks so the user knows the pane accepts up/down input.
//
// `height` is the total rows the pane should occupy. Borders eat 2 of them.
func (m model) renderTasks(width, height int) string {
	bs := m.borderStyle(paneTasks)
	base := bs.Width(width - bs.GetHorizontalBorderSize())
	innerHeight := height - base.GetVerticalFrameSize()
	if innerHeight < 0 {
		innerHeight = 0
	}
	style := base.Height(innerHeight).MaxWidth(width)
	innerWidth := width - style.GetHorizontalFrameSize()
	if innerWidth < 0 {
		innerWidth = 0
	}

	var b strings.Builder

	tasks := m.selectedProjectTasks()
	if len(tasks) == 0 {
		b.WriteString(dimStyle.Render("(none)"))
		return style.Render(clampLines(b.String(), innerHeight))
	}
	proj, _ := m.selectedProject()

	// When the selected task's dependency graph has more than one task in
	// it, draw that graph as a tree right above the table (see taskDepTree)
	// so its shape is explicit rather than left to the deps/age columns and
	// row highlighting alone. taskTreeMaxLines caps it from the same pane
	// height handleCenterClick uses, so the two stay in lockstep about how
	// many rows the tree consumed — see taskRowAtY.
	treeLines := taskDepTree(tasks, m.taskSel, proj.Integrating, innerWidth, taskTreeMaxLines(height))
	for _, l := range treeLines {
		b.WriteString(l)
		b.WriteString("\n")
	}

	cols := taskColumnWidths(innerWidth)
	b.WriteString(renderTaskHeader(cols))

	// Related-by-depends_on names for whichever task is selected, so rows
	// tied to it by an edge (either direction) get the dimmer "related"
	// treatment below — see relatedTaskNames.
	related := relatedTaskNames(tasks, m.taskSel)
	statusByName := taskStatusByName(tasks)

	// 1 chrome row above (the column header) which we just wrote, plus
	// whatever the tree above it used — so task data rows fit in
	// innerHeight-1-len(treeLines). Scroll the window so the selected row
	// stays centered when the list outgrows the pane.
	maxRows := innerHeight - 1 - len(treeLines)
	if maxRows < 0 {
		maxRows = 0
	}
	start, end := centerWindow(len(tasks), taskIndex(tasks, m.taskSel), maxRows)
	for _, t := range tasks[start:end] {
		b.WriteString("\n")
		state := taskRowPlain
		switch {
		case t.Path == m.taskSel:
			state = taskRowSelected
		case related[t.Name]:
			state = taskRowRelated
		}
		b.WriteString(renderTaskRow(t, cols, state, pendingDeps(t, statusByName), proj.Integrating))
	}
	return style.Render(clampLines(b.String(), innerHeight))
}

// relatedTaskNames returns the set of task names connected to the task at
// selPath by a depends_on edge in either direction — its own dependencies,
// plus every task that depends on it — so renderTasks can highlight the
// whole neighborhood of whichever task is selected. Returns nil if selPath
// doesn't match a task in tasks or that task has no edges at all, so the
// common case (nothing selected, or a leaf task with no deps or dependents)
// allocates nothing.
func relatedTaskNames(tasks []TaskView, selPath string) map[string]bool {
	var sel *TaskView
	for i := range tasks {
		if tasks[i].Path == selPath {
			sel = &tasks[i]
			break
		}
	}
	if sel == nil {
		return nil
	}
	var related map[string]bool
	for _, dep := range sel.DependsOn {
		if related == nil {
			related = map[string]bool{}
		}
		related[dep] = true
	}
	for _, t := range tasks {
		for _, dep := range t.DependsOn {
			if dep == sel.Name {
				if related == nil {
					related = map[string]bool{}
				}
				related[t.Name] = true
				break
			}
		}
	}
	return related
}

// taskStatusByName indexes tasks by name for pendingDeps' dependency-status
// lookups. Task names are unique within a project (taskgraph enforces it),
// so a plain map suffices.
func taskStatusByName(tasks []TaskView) map[string]task.Status {
	m := make(map[string]task.Status, len(tasks))
	for _, t := range tasks {
		m[t.Name] = t.Status
	}
	return m
}

// pendingDeps counts how many of t's depends_on names refer to a task that
// hasn't reached status:committed yet — i.e. how many of its dependencies
// are still actually blocking it. A dependency name absent from
// statusByName (already archived, or a graph inconsistency) counts as
// resolved: this column is about live blocking, not graph bookkeeping.
func pendingDeps(t TaskView, statusByName map[string]task.Status) int {
	n := 0
	for _, dep := range t.DependsOn {
		if s, ok := statusByName[dep]; ok && s != task.StatusCommitted {
			n++
		}
	}
	return n
}

// taskTreeHardCap bounds the dependency-graph tree's height even in a very
// tall pane — past a handful of rows the tree stops helping and starts
// pushing the table itself out of view, so this is the ceiling regardless
// of how much room taskTreeMaxLines would otherwise grant it.
const taskTreeHardCap = 6

// taskTreeMaxLines caps how many lines the dependency-graph tree above the
// Tasks table may use for a pane of paneHeight total rows: the same chrome
// budget (border + column header) as the table itself, minus room for at
// least one visible data row, then capped at taskTreeHardCap. renderTasks
// and handleCenterClick both call this with the same l.tasksH so the
// rendered tree and the mouse click-router's row math never disagree about
// how many lines the tree consumed — see taskRowAtY.
func taskTreeMaxLines(paneHeight int) int {
	budget := paneHeight - listPaneChromeRows - 1
	if budget <= 0 {
		return 0
	}
	if budget > taskTreeHardCap {
		return taskTreeHardCap
	}
	return budget
}

// taskDepTree renders the dependency graph containing the task at selPath
// as a tree, one line per task, when that graph — its dependencies and
// dependents, transitively — has more than one member; an isolated task
// with no edges at all (or selPath matching nothing) renders nothing. The
// graph's roots (members with no dependency inside the graph) start each
// branch; each branch descends through "depends on me" edges the way a
// build order would unfold. The selected task's own line renders bold so
// it's easy to spot inside its own graph.
//
// Line count, not just content, is capped at maxLines — a trailing dim
// "… N more" line replaces whatever didn't fit — because renderTasks and
// handleCenterClick both rely on len() of the result to keep the table's
// row math and the tree in lockstep (see taskTreeMaxLines); width only
// truncates each line's text, so it never affects that count.
func taskDepTree(tasks []TaskView, selPath, integrating string, width, maxLines int) []string {
	if maxLines <= 0 {
		return nil
	}
	var sel *TaskView
	for i := range tasks {
		if tasks[i].Path == selPath {
			sel = &tasks[i]
			break
		}
	}
	if sel == nil {
		return nil
	}

	order := make(map[string]int, len(tasks))
	viewOf := make(map[string]TaskView, len(tasks))
	depsOf := make(map[string][]string, len(tasks))
	dependentsOf := make(map[string][]string, len(tasks))
	for i, t := range tasks {
		order[t.Name] = i
		viewOf[t.Name] = t
		depsOf[t.Name] = t.DependsOn
		for _, dep := range t.DependsOn {
			dependentsOf[dep] = append(dependentsOf[dep], t.Name)
		}
	}

	// BFS the undirected union of edges to find sel's connected component —
	// everything reachable from it by a depends_on edge in either direction.
	component := map[string]bool{sel.Name: true}
	queue := []string{sel.Name}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, n := range depsOf[name] {
			if !component[n] {
				component[n] = true
				queue = append(queue, n)
			}
		}
		for _, n := range dependentsOf[name] {
			if !component[n] {
				component[n] = true
				queue = append(queue, n)
			}
		}
	}
	if len(component) <= 1 {
		return nil
	}

	var roots []string
	for name := range component {
		root := true
		for _, dep := range depsOf[name] {
			if component[dep] {
				root = false
				break
			}
		}
		if root {
			roots = append(roots, name)
		}
	}
	sort.Slice(roots, func(i, j int) bool { return order[roots[i]] < order[roots[j]] })

	// A member can have more than one dependency inside the graph, so a DFS
	// from every root can legitimately render it more than once (once per
	// parent branch) — the same convention dependency-tree tools like
	// `npm ls`/`mvn dependency:tree` use. safetyCap just guards against
	// unbounded output on a pathological graph; it is not the display cap.
	safetyCap := len(component) * 4
	var lines []string
	var walk func(name, prefix string, isLast bool, path map[string]bool)
	walk = func(name, prefix string, isLast bool, path map[string]bool) {
		if len(lines) >= safetyCap || path[name] {
			return
		}
		branch, childPrefix := "├── ", prefix+"│   "
		if isLast {
			branch, childPrefix = "└── ", prefix+"    "
		}
		style := taskViewStyle(viewOf[name])
		if name == sel.Name {
			style = style.Bold(true)
		}
		label := fmt.Sprintf("%s%s%s %s", prefix, branch, taskViewGlyph(viewOf[name], integrating), name)
		lines = append(lines, style.Render(truncate(label, width)))

		path[name] = true
		defer delete(path, name)

		children := append([]string(nil), dependentsOf[name]...)
		sort.Slice(children, func(i, j int) bool { return order[children[i]] < order[children[j]] })
		var visible []string
		for _, c := range children {
			if component[c] {
				visible = append(visible, c)
			}
		}
		for i, child := range visible {
			if len(lines) >= safetyCap {
				return
			}
			walk(child, childPrefix, i == len(visible)-1, path)
		}
	}
	for i, root := range roots {
		if len(lines) >= safetyCap {
			break
		}
		walk(root, "", i == len(roots)-1, map[string]bool{})
	}

	if len(lines) <= maxLines {
		return lines
	}
	shown := lines[:maxLines-1]
	shown = append(shown, dimStyle.Render(truncate(fmt.Sprintf("… %d more", len(lines)-(maxLines-1)), width)))
	return shown
}

// taskColumns holds the per-column character widths the tasks table renders
// with. Computed once per render from the pane's inner width so the header
// and every data row share the same alignment.
type taskColumns struct {
	name, model, harness, mcps, rules, deps, age, status int
}

// Column gap is one space; eight columns means seven gaps.
const (
	taskColGap            = 1
	taskColGaps           = 7
	taskColModelDefault   = 16
	taskColHarnessDefault = 22
	taskColMCPsDefault    = 18
	taskColRulesDefault   = 6
	taskColDepsDefault    = 6
	taskColAgeDefault     = 5
	taskColStatusDefault  = 10
	taskColMinNameWidth   = 4
	taskColMinTotalWidth  = taskColMinNameWidth + taskColModelDefault + taskColHarnessDefault + taskColMCPsDefault + taskColRulesDefault + taskColDepsDefault + taskColAgeDefault + taskColStatusDefault + taskColGaps*taskColGap
)

// taskColumnWidths sizes the eight columns to fill innerWidth. The model,
// harness, mcps, rules, deps, age and status columns get fixed defaults; the
// name column takes whatever's left. When the pane is too narrow to honour the
// defaults, columns shrink in this order — mcps (verbose) → deps → rules →
// harness → age → model — before name drops below its minimum. All but status
// can drop to 0 — they're informational, so truncating them to nothing is
// better than crowding name and status.
func taskColumnWidths(innerWidth int) taskColumns {
	c := taskColumns{
		name:    0,
		model:   taskColModelDefault,
		harness: taskColHarnessDefault,
		mcps:    taskColMCPsDefault,
		rules:   taskColRulesDefault,
		deps:    taskColDepsDefault,
		age:     taskColAgeDefault,
		status:  taskColStatusDefault,
	}
	required := func() int {
		gaps := 0
		for _, n := range []int{c.model, c.harness, c.mcps, c.rules, c.deps, c.age, c.status} {
			if n > 0 {
				gaps++
			}
		}
		return c.model + c.harness + c.mcps + c.rules + c.deps + c.age + c.status + gaps*taskColGap
	}
	// Shrink the optional informational columns when there isn't enough
	// room. Order: mcps (verbose) → deps (verbose) → rules (small) → harness
	// (the same for every task today) → age (small) → model.
	for innerWidth-required() < taskColMinNameWidth && c.mcps > 0 {
		c.mcps--
	}
	for innerWidth-required() < taskColMinNameWidth && c.deps > 0 {
		c.deps--
	}
	for innerWidth-required() < taskColMinNameWidth && c.rules > 0 {
		c.rules--
	}
	for innerWidth-required() < taskColMinNameWidth && c.harness > 0 {
		c.harness--
	}
	for innerWidth-required() < taskColMinNameWidth && c.age > 0 {
		c.age--
	}
	for innerWidth-required() < taskColMinNameWidth && c.model > 0 {
		c.model--
	}
	c.name = innerWidth - required()
	if c.name < taskColMinNameWidth {
		c.name = taskColMinNameWidth
	}
	// Status always survives — it's the at-a-glance signal. If even that
	// doesn't fit (super narrow pane), let it truncate when rendered.
	return c
}

// renderTaskHeader emits the column-header row in the title style so the
// table reads as one above its data.
func renderTaskHeader(c taskColumns) string {
	cells := []string{
		padCell("name", c.name),
		padCell("model", c.model),
		padCell("harness", c.harness),
		padCell("mcps", c.mcps),
		padCell("rules", c.rules),
		padCell("deps", c.deps),
		padCell("age", c.age),
		padCell("status", c.status),
	}
	return dimStyle.Render(strings.Join(nonEmpty(cells), strings.Repeat(" ", taskColGap)))
}

// selectedProjectTasks returns the task slice for the currently-selected
// project, or nil if no project is selected or the selection no longer
// exists in the projects snapshot.
func (m model) selectedProjectTasks() []TaskView {
	if m.projSel == "" || len(m.projects) == 0 {
		return nil
	}
	for _, p := range m.projects {
		if p.Path == m.projSel {
			return p.Tasks
		}
	}
	return nil
}

// taskRowState is the visual treatment renderTaskRow gives a row: the plain
// default (with just the status cell coloured), the bold/background "this
// is the selected row" treatment, or the dimmer "related to the selected
// row by a depends_on edge" treatment — one of sel's own dependencies, or a
// task that depends on sel — that lets the user see a task's dependency
// neighborhood at a glance by moving the selection onto it, without needing
// a dedicated graph column (see relatedTaskNames).
type taskRowState int

const (
	taskRowPlain taskRowState = iota
	taskRowSelected
	taskRowRelated
)

// renderTaskRow lays one task out as a row in the table: name | model |
// harness | mcps | rules | deps | age | status. model and harness are what the
// task actually ran under once known (TaskView mirrors task.DisplayModel /
// DisplayHarness), otherwise what it requested. Each cell is padded to its column
// width so the columns line up; columns sized to 0 by taskColumnWidths drop
// out entirely. pending is the row's already-computed pendingDeps count —
// how many of its dependencies aren't committed yet — rendered in the deps
// cell instead of the dependency names themselves, which don't fit a
// narrow column once a task has more than one or two. integrating is the task
// the project's commit agent is landing ("" when none), which tells an
// integrating success task from a queued one.
//
// A row whose task is somewhere in the integration pipeline gets a trailing
// dim hint after the status (taskRowHint): its queue position, the
// dependencies it waits on, or its last conflict. The status column's width
// is not enough for it, so the hint is laid out past the table's last column
// and simply clipped by the pane.
//
// In the plain state the status column is the only one that carries
// colour, same palette as the project status indicator so the eye learns
// one mapping. The selected and related states instead recolour the whole
// row uniformly (selected: the same accent used elsewhere for "active
// selection"; related: a dimmer, distinct hue) so the highlight reads at a
// glance without competing with the status colouring.
func renderTaskRow(t TaskView, c taskColumns, state taskRowState, pending int, integrating string) string {
	row := renderTaskRowCells(t, c, state, pending)
	if hint := taskRowHint(t, integrating); hint != "" && c.status > 0 {
		row += " " + dimStyle.Render(hint)
	}
	return row
}

// taskRowHint is the dim note after a task row's status that says where the
// task is in the integration pipeline (docs/parallel-task-worktrees.md D5):
//
//   - "integrating" for the task the commit agent is landing;
//   - "queue #2" for a task waiting in the commit queue;
//   - "waiting on X (integrating)" for a task whose dependencies finished but
//     have not landed yet, so it cannot start;
//   - "conflict in a.go, b.go (attempt 2/3)" for a task re-running, or
//     blocked, after its integration failed;
//   - "exclusive: invalid hint: ..." for a ready task whose touches or areas
//     scheduling ignores, so it runs alone.
//
// Empty for every other task.
func taskRowHint(t TaskView, integrating string) string {
	switch {
	case t.Status == task.StatusSuccess && t.Name == integrating:
		return "integrating"
	case t.QueuePos > 0:
		return fmt.Sprintf("queue #%d", t.QueuePos)
	case t.Integration != nil && t.Status != task.StatusCommitted:
		return integrationHint(t)
	case len(t.WaitingOn) > 0:
		names := make([]string, len(t.WaitingOn))
		for i, n := range t.WaitingOn {
			names[i] = n
			if n == integrating {
				names[i] += " (integrating)"
			}
		}
		return "waiting on " + strings.Join(names, ", ")
	case t.Status == task.StatusReady && strings.HasPrefix(t.ExclusiveReason, taskgraph.ExclusiveInvalidHint):
		return "exclusive: " + t.ExclusiveReason
	}
	return ""
}

// integrationHint describes a task's last failed integration for its row
// hint: what failed, where, and which attempt the task is on.
func integrationHint(t TaskView) string {
	in := t.Integration
	var what string
	switch in.Result {
	case "conflict":
		what = "conflict"
		if len(in.Files) > 0 {
			what += " in " + strings.Join(in.Files, ", ")
		} else if in.Repo != "" {
			what += " in " + in.Repo
		}
	case "verify_failed":
		what = "build check failed"
		if in.Repo != "" {
			what += " in " + in.Repo
		}
	case "partial":
		what = "partially integrated"
	default:
		what = "integration error"
		if in.Repo != "" {
			what += " in " + in.Repo
		}
	}
	return fmt.Sprintf("%s (attempt %d/%d)", what, t.Attempts+1, task.MaxAttempts+1)
}

func renderTaskRowCells(t TaskView, c taskColumns, state taskRowState, pending int) string {
	model := t.Model
	if model == "" {
		// Defensive: TaskView already resolves this (task.DisplayModel), but
		// nothing in this file guarantees that path was taken — display the
		// requested default so a stray empty value doesn't render blank.
		model = task.ModelDefault
	}
	harness := shortHarness(t.Harness)
	if harness == "" {
		harness = task.HarnessDefault
	}
	mcps := strings.Join(t.StaticMCPs, ",")
	if mcps == "" {
		mcps = "-"
	}
	rules := "-"
	if n := len(t.Policies); n > 0 {
		rules = strconv.Itoa(n)
	}
	deps := "-"
	if len(t.DependsOn) > 0 {
		deps = strconv.Itoa(pending)
	}
	age := "-"
	if !t.CreatedAt.IsZero() {
		age = formatAge(time.Since(t.CreatedAt))
	}
	status := string(t.Status)

	cells := []string{
		padCell(truncate(t.Name, c.name), c.name),
		padCell(truncate(model, c.model), c.model),
		padCell(truncate(harness, c.harness), c.harness),
		padCell(truncate(mcps, c.mcps), c.mcps),
		padCell(truncate(rules, c.rules), c.rules),
		padCell(truncate(deps, c.deps), c.deps),
		padCell(truncate(age, c.age), c.age),
		padCell(truncate(status, c.status), c.status),
	}
	gap := strings.Repeat(" ", taskColGap)
	plain := strings.Join(nonEmpty(cells), gap)
	switch state {
	case taskRowSelected:
		return sessionRowSelectedStyle.Render(padToWidth(plain, c.totalWidth()))
	case taskRowRelated:
		return taskRowRelatedStyle.Render(padToWidth(plain, c.totalWidth()))
	}
	// Re-emit non-status cells as plain and recolour just the status cell so
	// the table tints stay subtle.
	if c.status > 0 {
		nonStatus := nonEmpty(cells[:7])
		joined := strings.Join(nonStatus, gap)
		statusCell := taskViewStyle(t).Render(truncate(status, c.status))
		statusCell = padCell(statusCell, c.status)
		if joined == "" {
			return statusCell
		}
		return joined + gap + statusCell
	}
	return plain
}

// shortHarness elides a harness for the narrow column: an sbx template image
// reference loses its registry/org path ("slimslenderslacks/claude-code-acp:0.90.0"
// → "claude-code-acp:0.90.0"), which is identical across today's templates
// and would otherwise eat the whole cell before the distinguishing part. The
// task file's resolved_harness keeps the full reference.
func shortHarness(h string) string {
	if i := strings.LastIndex(h, "/"); i >= 0 && i < len(h)-1 {
		return h[i+1:]
	}
	return h
}

// formatAge renders d as a compact, single-unit-pair age string in the
// style of kubectl's AGE column (e.g. "45s", "12m", "3h", "5d", "2y") so it
// fits the tasks table's narrow age column regardless of how old the task
// is. Negative durations (a clock skew edge case) render as "0s".
func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		days := int(d.Hours() / 24)
		if days < 365 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dy", days/365)
	}
}

// totalWidth is the rendered width of a row including gaps. Used by the
// selected-row highlight so the accent background fills the full column.
func (c taskColumns) totalWidth() int {
	w := 0
	gaps := 0
	for _, n := range []int{c.name, c.model, c.harness, c.mcps, c.rules, c.deps, c.age, c.status} {
		if n > 0 {
			w += n
			gaps++
		}
	}
	if gaps > 1 {
		w += (gaps - 1) * taskColGap
	}
	return w
}

// padCell pads s to exactly width visible columns on the right with spaces,
// or returns "" when width is 0 (column dropped). It's used both for header
// and data cells so columns align by character count regardless of styling.
func padCell(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

// nonEmpty returns a new slice with empty strings dropped, preserving order.
// Used to assemble row text without leading/trailing/duplicate gaps when a
// column has been dropped. A fresh slice is allocated so callers can pass
// sub-slices of the same backing array (e.g. cells, cells[:4]) without one
// call clobbering the other.
func nonEmpty(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// taskStatusStyle picks the same colour palette renderStatus uses for
// project status, plus a couple of task-specific cases. Falls back to dim
// for unknown values. success is in the running colour: the task is queued for
// integration, or being integrated, and not done until it is committed.
func taskStatusStyle(s task.Status) lipgloss.Style {
	switch s {
	case task.StatusReady:
		return statusReady
	case task.StatusRunning, task.StatusSuccess:
		return statusRunning
	case task.StatusCommitted:
		return statusDone
	case task.StatusBlocked:
		return statusBlocked
	case task.StatusFailed:
		return statusBlocked
	}
	return dimStyle
}

// renderFooter draws the bottom hint line, led by the inbox badge (which is
// shown with every variant, so it is never hidden). Variants, in precedence
// order:
//
//   - statusMsg set (e.g. tab-attach failure, "created project foo"): the
//     message replaces the hint so the user can't miss it.
//   - Work-streams pane focused: the hint advertises `:` — the single entry
//     point to the command menu — rather than listing every command inline.
//   - Default: the regular keybinding hint.
//
// All variants are truncated to the terminal width so a long string can't
// push the line past the screen edge (which on bubbletea altscreen wraps it
// onto a phantom row that scrolls the rest of the UI up).
func (m model) renderFooter() string {
	text := m.statusMsg
	style := statusErrStyle
	if text == "" {
		zoomHint := "z: maximize pane"
		if m.zoomed {
			zoomHint = "z: restore panes"
		}
		hiddenHint := "tp: show hidden"
		if m.showHidden {
			hiddenHint = "tp: hide hidden"
		}
		mouseHint := "select mode (m: mouse clicks)"
		if m.mouseCapture {
			mouseHint = "mouse mode (m: select text)"
		}
		base := mouseHint + "  •  y: copy selected  •  ⌥j/⌥k: switch center pane  •  ⌥h/⌥l: switch column  •  j/k: select in pane  •  " + zoomHint + "  •  tl/tr: toggle sessions/detail column  •  " + hiddenHint + "  •  enter/click: attach  •  q: quit"
		// Leading, so a narrow terminal's truncation cuts the generic hints first.
		if hint := m.manageHint(); hint != "" {
			base = hint + "  •  " + base
		}
		if m.acpCh != nil {
			base += "  •  a: acp tabs"
		}
		if m.inboxCh != nil {
			base += "  •  I: inbox"
		}
		if m.focus == paneProjects {
			base += "  •  :"
		}
		text = base + "  •  focus: " + paneName(m.focus)
		style = hintStyle
	}
	badge := m.inboxBadge()
	if badge != "" {
		badge += "  "
	}
	if m.width > 0 {
		text = truncate(text, max(m.width-lipgloss.Width(badge), 0))
	}
	return badge + style.Render(text)
}

func paneName(p pane) string {
	switch p {
	case paneSessions:
		return "sessions"
	case paneProjectDetail:
		return "detail"
	case paneTasks:
		return "tasks"
	default: // paneProjects
		return "work streams"
	}
}

// Run launches the TUI. It scans the given roots for projects and live-updates
// the gallery as files change; the sessions pane is fed by sessCh, which the
// caller wires up to a real source (the daemon's WatchSessions) or leaves nil
// for standalone/demo mode. When sessionsRoot is non-empty, Run also watches that ACP
// sessions root and feeds the `a`-key tab view one tab per live ACP session.
// When postOfficeRoot is non-empty, Run opens the post-office store there and
// feeds the `I`-key inbox from it; the feed is file-based, so it works with no
// daemon.
// Run blocks until the user quits or ctx is cancelled.
//
// The mouse starts uncaptured so the terminal's native click-drag selection
// works; `m` turns on cell-motion capture (click to focus/select/attach) and
// back off — see model.mouseCapture.
// Attaching to a non-ACP session focuses its terminal tab through tabs (nil
// uses a default terminal.TabLauncher), so the TUI keeps running in its own
// tab while the user works in the session's.
func Run(ctx context.Context, roots []string, sessCh <-chan []SessionView, sessionsRoot, postOfficeRoot string, interactive InteractiveLauncher, tabs TabFocuser) error {
	tuiCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var ch <-chan []ProjectView
	if len(roots) > 0 {
		ch = WatchProjects(tuiCtx, roots, time.Second)
	}
	m := newModel(ch, sessCh, newTabAttacher(tabs))
	// The `:session`/`:orch`/`:workspace` commands need a launcher wired to the daemon's
	// runner (integrated mode). Standalone `orch tui` passes nil and those
	// commands report they're unavailable.
	m.interactive = interactive
	// Watch ACP sessions for the tab view when a sessions root is configured
	// (daemon mode with --acp-kit). Standalone `orch tui` passes "" and gets no
	// ACP tabs, matching its nil sessions source.
	if sessionsRoot != "" {
		m.acpCh = WatchACPSessions(tuiCtx, sessionsRoot, 0)
		m.acpRemove = session.Store{Root: sessionsRoot}.Remove
	}
	// An unusable store costs only the inbox, not the whole TUI.
	if postOfficeRoot != "" {
		if store, err := postoffice.Open(postOfficeRoot); err != nil {
			m.statusMsg = "inbox unavailable: " + err.Error()
		} else {
			m.inboxStore = store
			m.inboxCh = WatchInbox(tuiCtx, store, time.Second)
			m.inboxBell = os.Getenv(EnvInboxBell) != "0"
		}
	}
	// projectRoot backs `:archive`'s backup-directory computation. Standalone
	// tui mode without any --root leaves it empty.
	if len(roots) > 0 {
		m.projectRoot = roots[0]
	}

	p := tea.NewProgram(
		m,
		tea.WithAltScreen(),
		tea.WithContext(tuiCtx),
	)
	if _, err := p.Run(); err != nil {
		return fmt.Errorf("tui: %w", err)
	}
	return nil
}
