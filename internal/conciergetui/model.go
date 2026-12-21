package conciergetui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// phase is where the chat is in its life.
type phase int

const (
	phaseSummoning phase = iota // waiting for the summon to answer
	phaseAttaching              // dialing the session relay
	phaseReady                  // attached: prompts can be sent
	phaseEnded                  // the concierge session is over
)

// Timings, variables so tests can shorten them.
var (
	// attachTimeout bounds attaching to the relay after a summon (or a
	// drop): the session may not be listed for a moment after it starts.
	attachTimeout = time.Minute
	// attachRetry is the pause between relay dial attempts.
	attachRetry = 500 * time.Millisecond
	// promptRetry and promptWait: a prompt the relay refuses because it is
	// not connected to the session yet is sent again every promptRetry for
	// up to promptWait, as internal/tui's remote ACP tabs do.
	promptRetry = 100 * time.Millisecond
	promptWait  = 5 * time.Second
	// sandboxPoll is how often the interactive sessions are listed, to
	// report the concierge's sandboxes opening and closing.
	sandboxPoll = 2 * time.Second
	// spinnerTick is how often the spin-up spinner advances a frame.
	spinnerTick = 100 * time.Millisecond
)

// Messages the model handles besides keys and window sizes.
type (
	// summonedMsg is the summon's answer; [Run] sends it.
	summonedMsg struct {
		sid      string
		existing bool
		err      error
	}
	attachedMsg struct {
		gen   int
		relay Relay
		err   error
	}
	relayMsg struct {
		gen int
		m   api.RelayMessage
		err error
	}
	promptSentMsg struct {
		gen int
		err error
	}
	cancelSentMsg struct{ err error }
	// placedMsg is the answer to the summon ctrl+t re-sends with a new
	// placement.
	placedMsg struct {
		placement terminal.Placement
		err       error
	}
	resendMsg    struct{}
	spinTick     struct{}
	sandboxTick  struct{}
	sandboxesMsg struct {
		list []Sandbox
		err  error
	}
)

// Model is the chat's bubbletea model. Make one with [New]; [Run] drives it.
type Model struct {
	ctx    context.Context
	client Client

	phase    phase
	sid      string
	existing bool
	// err is the failure the chat quit on: the summon or the attach.
	err error

	relay Relay
	// gen counts relay connections, so a read from a closed one is
	// dropped.
	gen int
	// offset is the last frame seen, to resume after on a re-attach; -1
	// before any.
	offset int64
	// live is set once the relay's replay has caught up.
	live bool

	// running is set while a turn runs (or a prompt is on its way);
	// cancelling once a cancel was sent for it.
	running, cancelling bool
	// pending is the prompt sent until the relay reports its turn running;
	// one refused as not connected yet is sent again until deadline.
	pending  string
	deadline time.Time

	// placement is where the concierge's sandboxes open their terminals,
	// as last sent with a summon; placing is set while ctrl+t's summon is
	// on its way.
	placement terminal.Placement
	placing   bool

	// sandboxes is the concierge sandboxes' last seen status by tab name;
	// nil before the first listing, which is taken as the baseline.
	sandboxes map[string]string

	// spinning is set from the start until the agent first shows output
	// (or, joining a running concierge, its conversation arrives), or the
	// chat fails or ends; frame is the spinner's frame while it is.
	spinning bool
	frame    int

	tr     transcript
	input  lineInput
	width  int
	height int
	// scroll is how many lines the view is scrolled up from the bottom.
	scroll int
}

// New is the model for a chat with the concierge through c. ctx bounds
// every request it makes.
func New(ctx context.Context, c Client) *Model {
	return &Model{ctx: ctx, client: c, offset: -1, tr: newTranscript(), spinning: true}
}

// Err is the failure the chat quit on, or nil.
func (m *Model) Err() error { return m.err }

// Init starts the spin-up spinner: [Run] summons and sends the answer.
func (m *Model) Init() tea.Cmd { return m.tickSpinner() }

// tickSpinner schedules the spinner's next frame.
func (m *Model) tickSpinner() tea.Cmd {
	return tea.Tick(spinnerTick, func(time.Time) tea.Msg { return spinTick{} })
}

// Update handles one message.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tea.KeyMsg:
		return m, m.key(msg)
	case summonedMsg:
		if msg.err != nil {
			m.err, m.spinning = summonError(msg.err), false
			return m, tea.Quit
		}
		m.sid, m.existing, m.phase = msg.sid, msg.existing, phaseAttaching
		// A new concierge's spin-up is the spinner's to show, and the
		// header has the session.
		if msg.existing {
			m.tr.status("the concierge was already running (" + msg.sid + "); joining its conversation")
		}
		return m, tea.Batch(m.dial(), m.listSandboxes())
	case attachedMsg:
		if msg.gen != m.gen {
			if msg.relay != nil {
				msg.relay.Close()
			}
			return m, nil
		}
		if msg.err != nil {
			m.err = fmt.Errorf("attaching to the concierge's session %s: %s", m.sid, api.Message(msg.err))
			m.spinning = false
			return m, tea.Quit
		}
		m.relay, m.phase = msg.relay, phaseReady
		return m, m.next()
	case relayMsg:
		if msg.gen != m.gen {
			return m, nil
		}
		return m, m.relayMessage(msg)
	case promptSentMsg:
		if msg.gen == m.gen && msg.err != nil {
			m.running, m.pending = false, ""
			m.tr.fail("not sent: " + msg.err.Error())
		}
		return m, nil
	case cancelSentMsg:
		if msg.err != nil {
			m.cancelling = false
			m.tr.fail("cancel not sent: " + msg.err.Error())
		}
		return m, nil
	case placedMsg:
		m.placing = false
		if msg.err != nil {
			m.tr.fail("placement not changed: " + api.Message(msg.err))
			return m, nil
		}
		m.placement = msg.placement
		m.tr.status("new sandbox terminals open in a " + string(msg.placement))
		return m, nil
	case resendMsg:
		if m.pending == "" || m.relay == nil {
			return m, nil
		}
		m.running = true
		return m, m.prompt(m.pending)
	case spinTick:
		if !m.spinning {
			return m, nil
		}
		m.frame++
		return m, m.tickSpinner()
	case sandboxTick:
		return m, m.listSandboxes()
	case sandboxesMsg:
		if msg.err == nil {
			m.noteSandboxes(msg.list)
		}
		return m, tea.Tick(sandboxPoll, func(time.Time) tea.Msg { return sandboxTick{} })
	}
	return m, nil
}

// summonError says why the concierge could not be summoned.
func summonError(err error) error {
	var se *api.StatusError
	if errors.As(err, &se) && (se.Status == http.StatusConflict || se.Status == http.StatusNotFound) {
		return fmt.Errorf("the concierge is unavailable: %s (the daemon needs --acp-image, and --concierge not off)", se.Msg)
	}
	return fmt.Errorf("summoning the concierge: %s", api.Message(err))
}

// key handles a keystroke: ctrl+c and esc cancel a running turn, ctrl+c at
// an idle prompt and ctrl+d quit, ctrl+t flips the placement, the scroll keys
// scroll and the rest edit the input line, whose enter sends it.
func (m *Model) key(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "ctrl+t":
		return m.flipPlacement()
	case "ctrl+c":
		if m.running && m.relay != nil {
			return m.cancel()
		}
		return tea.Quit
	case "ctrl+d":
		return tea.Quit
	case "esc":
		if m.running && m.relay != nil {
			return m.cancel()
		}
		m.input.reset()
		return nil
	case "pgup":
		m.scroll += max(m.bodyHeight()-1, 1)
		return nil
	case "pgdown":
		m.scroll = max(m.scroll-max(m.bodyHeight()-1, 1), 0)
		return nil
	case "up":
		m.scroll++
		return nil
	case "down":
		m.scroll = max(m.scroll-1, 0)
		return nil
	}
	if !m.input.update(msg) {
		return nil
	}
	text := m.input.value()
	switch {
	case text == "":
		return nil
	case m.phase == phaseEnded:
		m.tr.fail("the concierge session has ended; ctrl+d quits")
		return nil
	case m.relay == nil:
		m.tr.status("not attached yet; wait a moment")
		return nil
	case m.running:
		m.tr.status("a turn is running; wait for it, or esc to cancel it")
		return nil
	}
	m.input.reset()
	m.scroll = 0
	m.tr.typed(text)
	m.running, m.pending, m.deadline = true, text, time.Now().Add(promptWait)
	return m.prompt(text)
}

// flipPlacement switches new sandbox terminals between a tab and a panel
// (from the terminal's default, to a tab: Rex's default is a panel) by
// summoning the running concierge again with the other placement.
func (m *Model) flipPlacement() tea.Cmd {
	switch {
	case m.phase == phaseSummoning:
		m.tr.status("the concierge is being summoned; wait a moment")
		return nil
	case m.phase == phaseEnded:
		m.tr.fail("the concierge session has ended; ctrl+d quits")
		return nil
	case m.placing:
		return nil
	}
	next := terminal.PlacementTab
	if m.placement == terminal.PlacementTab {
		next = terminal.PlacementPanel
	}
	m.placing = true
	return func() tea.Msg {
		_, _, err := m.client.Summon(m.ctx, next)
		return placedMsg{placement: next, err: err}
	}
}

// placementLabel is the placement for the header.
func placementLabel(p terminal.Placement) string {
	if p == terminal.PlacementDefault {
		return "terminals: default"
	}
	return "terminals: " + string(p)
}

func (m *Model) cancel() tea.Cmd {
	if m.cancelling {
		return nil
	}
	m.cancelling = true
	m.tr.status("cancelling the turn…")
	rc := m.relay
	return func() tea.Msg { return cancelSentMsg{err: rc.Cancel(m.ctx)} }
}

func (m *Model) prompt(text string) tea.Cmd {
	rc, gen := m.relay, m.gen
	return func() tea.Msg { return promptSentMsg{gen: gen, err: rc.Prompt(m.ctx, text)} }
}

// dial attaches to the session relay, resuming after the last frame seen,
// retrying while the session is not found yet or the daemon does not answer.
func (m *Model) dial() tea.Cmd {
	m.gen++
	gen, sid, replay := m.gen, m.sid, ""
	if m.offset >= 0 {
		replay = api.ReplayAfter(m.offset)
	}
	return func() tea.Msg {
		deadline := time.Now().Add(attachTimeout)
		for {
			rc, err := m.client.Dial(m.ctx, sid, replay)
			if err == nil {
				return attachedMsg{gen: gen, relay: rc}
			}
			var se *api.StatusError
			if m.ctx.Err() != nil || time.Now().After(deadline) || (errors.As(err, &se) && se.Status != http.StatusNotFound) {
				return attachedMsg{gen: gen, err: err}
			}
			select {
			case <-m.ctx.Done():
				return attachedMsg{gen: gen, err: m.ctx.Err()}
			case <-time.After(attachRetry):
			}
		}
	}
}

// next reads the relay's next message.
func (m *Model) next() tea.Cmd {
	rc, gen := m.relay, m.gen
	return func() tea.Msg {
		msg, err := rc.Next(m.ctx)
		return relayMsg{gen: gen, m: msg, err: err}
	}
}

// relayMessage folds one relay message into the chat and reads the next.
func (m *Model) relayMessage(msg relayMsg) tea.Cmd {
	if msg.err != nil {
		if errors.Is(msg.err, io.EOF) {
			return m.ended("")
		}
		if m.ctx.Err() != nil {
			return nil
		}
		return m.reattach("the connection to the daemon dropped (" + msg.err.Error() + ")")
	}
	r := msg.m
	switch r.T {
	case api.MsgReplay, api.MsgFrame:
		m.offset = r.Offset
		if rec, ok := acpclient.ParsePromptRecord(r.Frame); ok {
			m.tr.recorded(promptText(rec))
			m.spinning = false
		} else if ev, ok := acpclient.ParseStreamFrame(r.Frame); ok {
			m.tr.apply(ev)
			if ev.Kind == acpclient.EventToolCall || ev.Kind == acpclient.EventStream && ev.Text != "" {
				m.spinning = false
			}
		}
		if m.existing {
			m.spinning = false
		}
	case api.MsgLive:
		m.live = true
		if m.existing {
			m.spinning = false
		}
	case api.MsgTurn:
		if r.State == api.TurnRunning {
			m.running, m.pending, m.spinning = true, "", false
			break
		}
		wasCancelling := m.cancelling
		m.running, m.cancelling = false, false
		m.tr.apply(acpclient.Event{State: acpclient.StateCompleted, StopReason: r.StopReason})
		switch {
		case r.StopReason == "cancelled" || wasCancelling && r.StopReason != "":
			m.tr.status("turn cancelled")
		case r.StopReason == "error":
			m.tr.fail("the turn ended with an error")
		}
	case api.MsgError:
		m.running = false
		if r.Code == api.CodeUnavailable && m.pending != "" && time.Now().Before(m.deadline) {
			return tea.Batch(m.next(), tea.Tick(promptRetry, func(time.Time) tea.Msg { return resendMsg{} }))
		}
		m.pending = ""
		m.tr.fail("not sent: " + r.Message)
	case api.MsgEnded:
		if r.Reason == api.EndedDaemonStopping {
			return m.reattach("the daemon is restarting")
		}
		return m.ended(r.Reason)
	}
	return m.next()
}

// reattach closes the relay and dials it again, after the last frame seen.
func (m *Model) reattach(why string) tea.Cmd {
	m.closeRelay()
	m.phase, m.live, m.running, m.cancelling, m.pending = phaseAttaching, false, false, false, ""
	m.tr.status(why + "; re-attaching")
	return m.dial()
}

// ended marks the concierge session over.
func (m *Model) ended(reason string) tea.Cmd {
	m.closeRelay()
	m.phase, m.running, m.cancelling, m.pending, m.spinning = phaseEnded, false, false, "", false
	text := "the concierge session has ended"
	if reason != "" {
		text += " (" + reason + ")"
	}
	m.tr.fail(text + "; ctrl+d quits")
	return nil
}

func (m *Model) closeRelay() {
	if m.relay != nil {
		m.relay.Close()
		m.relay = nil
	}
}

// promptText is how a recorded prompt shows, as internal/tui shows it.
func promptText(rec acpclient.PromptRecord) string {
	switch {
	case rec.Sender != "":
		return "[from " + rec.Sender + "] " + rec.Text
	case rec.Injected:
		return "[injected] " + rec.Text
	}
	return rec.Text
}

func (m *Model) listSandboxes() tea.Cmd {
	return func() tea.Msg {
		list, err := m.client.Sandboxes(m.ctx)
		return sandboxesMsg{list: list, err: err}
	}
}

// noteSandboxes reports the concierge sandboxes that opened, closed or
// reopened since the last listing. The first listing is the baseline.
func (m *Model) noteSandboxes(list []Sandbox) {
	first := m.sandboxes == nil
	seen := map[string]string{}
	for _, s := range list {
		if s.Kind != SandboxKind || s.Name == "" {
			continue
		}
		seen[s.Name] = s.Status
		prev, known := m.sandboxes[s.Name]
		sb := s.Sandbox
		if sb == "" {
			sb = s.Name
		}
		switch {
		case first || prev == s.Status:
		case !known && s.Status == "running":
			text := "sandbox " + sb + " is up: its terminal opened, " + s.Name
			if s.Cwd != "" {
				text += ", in " + s.Cwd
			}
			m.tr.status(text)
		case !known:
			m.tr.status("sandbox " + sb + " was launched; its tab " + s.Name + " has already closed")
		case s.Status == "running":
			m.tr.status("sandbox " + sb + ": tab " + s.Name + " reopened")
		default:
			m.tr.status("sandbox " + sb + ": tab " + s.Name + " closed; the sandbox stays until you remove it (sbx rm " + sb + ")")
		}
	}
	m.sandboxes = seen
}

// bodyHeight is the most transcript rows the view shows: the window less
// the header, the spinner line while it shows, the input line and the
// hint. A shorter transcript is drawn as it is, not padded, so the input
// follows its last line.
func (m *Model) bodyHeight() int {
	h := m.height
	if h <= 0 {
		h = 24
	}
	if m.spinning {
		h--
	}
	return max(h-3, 1)
}

// spinnerLine is the transient line above the input while the concierge
// spins up, or its conversation loads.
func (m *Model) spinnerLine(width int) string {
	text := "spinning up the concierge in a local sandbox — an agent that can create other agents' sandboxes…"
	if m.existing {
		text = "loading the concierge's conversation…"
	}
	glyph := spinnerFrames[m.frame%len(spinnerFrames)]
	return statusStyle.Render(truncate(glyph+" "+text, width))
}

func (m *Model) state() string {
	switch m.phase {
	case phaseSummoning:
		return "summoning…"
	case phaseAttaching:
		return "attaching…"
	case phaseEnded:
		return "ended"
	}
	switch {
	case m.cancelling:
		return "cancelling…"
	case m.running:
		return "working…"
	case !m.live:
		return "loading the conversation…"
	}
	return "ready"
}

// View draws the header, the transcript's tail (scrolled up by scroll),
// the spinner line while the concierge spins up, the input line right
// after it and the key hint below that. A transcript
// shorter than the window is not padded: the input sits under its last
// line rather than at the bottom of the screen.
func (m *Model) View() string {
	w := m.width
	if w <= 0 {
		w = 80
	}
	head := "concierge"
	if m.sid != "" {
		head += " · " + m.sid
	}
	tail := " · " + placementLabel(m.placement) + " · " + m.state()
	head = headStyle.Render(truncate(head, w-len(tail))) + dimStyle.Render(tail)

	lines := m.tr.lines(w)
	h := m.bodyHeight()
	m.scroll = min(m.scroll, max(len(lines)-h, 0))
	end := len(lines) - m.scroll
	body := lines[max(end-h, 0):end]

	hint := "enter send · ctrl+t tab/panel · ctrl+c/ctrl+d quit · pgup/pgdn scroll"
	if m.running {
		hint = "esc/ctrl+c cancel the turn · ctrl+d quit · pgup/pgdn scroll"
	}
	if m.scroll > 0 {
		hint = fmt.Sprintf("↓ %d more below · ", m.scroll) + hint
	}

	var b strings.Builder
	b.WriteString(head + "\n")
	for _, l := range body {
		b.WriteString(l + "\n")
	}
	if m.spinning {
		b.WriteString(m.spinnerLine(w) + "\n")
	}
	b.WriteString(m.input.view(w) + "\n")
	b.WriteString(dimStyle.Render(truncate(hint, w)))
	return b.String()
}
