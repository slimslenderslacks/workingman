package conciergetui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeRelay is a Relay whose messages the test pushes.
type fakeRelay struct {
	msgs chan api.RelayMessage

	mu      sync.Mutex
	prompts []string
	cancels int
	closed  bool
}

func newFakeRelay() *fakeRelay { return &fakeRelay{msgs: make(chan api.RelayMessage, 16)} }

func (r *fakeRelay) Hello() api.RelayHello {
	return api.RelayHello{T: api.MsgHello, Session: SessionKey, Mode: api.ModeInteractive}
}

func (r *fakeRelay) Next(ctx context.Context) (api.RelayMessage, error) {
	select {
	case m, ok := <-r.msgs:
		if !ok {
			return api.RelayMessage{}, io.EOF
		}
		return m, nil
	case <-ctx.Done():
		return api.RelayMessage{}, ctx.Err()
	}
}

func (r *fakeRelay) Prompt(_ context.Context, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prompts = append(r.prompts, text)
	return nil
}

func (r *fakeRelay) Cancel(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancels++
	return nil
}

func (r *fakeRelay) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *fakeRelay) sent() ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.prompts...), r.cancels
}

// fakeClient is a Client over one fakeRelay.
type fakeClient struct {
	relay     *fakeRelay
	summonErr error
	existing  bool
	// dialErrs are returned by the first dials, in order.
	dialErrs  []error
	sandboxes []Sandbox

	mu         sync.Mutex
	summons    int
	placements []terminal.Placement
	unsummons  int
	dials      []string
	attached   bool
}

func (c *fakeClient) Summon(_ context.Context, p terminal.Placement) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.summons++
	c.placements = append(c.placements, p)
	if c.summonErr != nil {
		return "", false, c.summonErr
	}
	return SessionKey, c.existing, nil
}

func (c *fakeClient) Unsummon(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unsummons++
	return nil
}

func (c *fakeClient) Dial(_ context.Context, sid, replay string) (Relay, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dials = append(c.dials, sid+"|"+replay)
	if len(c.dialErrs) > 0 {
		err := c.dialErrs[0]
		c.dialErrs = c.dialErrs[1:]
		return nil, err
	}
	return c.relay, nil
}

func (c *fakeClient) Sandboxes(context.Context) ([]Sandbox, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Sandbox(nil), c.sandboxes...), nil
}

func (c *fakeClient) AttachTerminal(ctx context.Context, _ func(error)) error {
	c.mu.Lock()
	c.attached = true
	c.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (c *fakeClient) counts() (summons, unsummons int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.summons, c.unsummons
}

func chunk(text string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s", "update": map[string]any{
			"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text},
		}},
	})
	return b
}

func toolCall(id, title, status string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s", "update": map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": id, "title": title, "kind": "execute", "status": status,
		}},
	})
	return b
}

func promptRecord(t *testing.T, text string) json.RawMessage {
	t.Helper()
	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "session/prompt",
		"params": map[string]any{"sessionId": "s", "prompt": []map[string]any{{"type": "text", "text": text}}},
	})
	line := acpclient.PromptRecordLine(req)
	if line == nil {
		t.Fatal("no prompt record")
	}
	return line
}

// exec runs cmd and the commands of any batch it returns, except those that
// would block on the relay, and returns their messages.
func exec(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if b, ok := msg.(tea.BatchMsg); ok {
			var out []tea.Msg
			for _, c := range b {
				out = append(out, exec(c)...)
			}
			return out
		}
		return []tea.Msg{msg}
	case <-time.After(200 * time.Millisecond):
		return nil // a relay read, or a tick
	}
}

func send(m *Model, msgs ...tea.Msg) {
	for _, msg := range msgs {
		m.Update(msg)
	}
}

func typeText(m *Model, s string) tea.Cmd {
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	return cmd
}

func relay(m *Model, r api.RelayMessage) tea.Cmd {
	_, cmd := m.Update(relayMsg{gen: m.gen, m: r})
	return cmd
}

// attached is a model that has summoned the concierge and attached to its
// relay.
func attached(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	c := &fakeClient{relay: newFakeRelay()}
	m := New(context.Background(), c)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	if !strings.Contains(m.View(), "summoning") {
		t.Errorf("before the summon answers: %q", m.View())
	}
	_, cmd := m.Update(summonedMsg{sid: SessionKey})
	if m.phase != phaseAttaching || !strings.Contains(m.View(), "attaching") {
		t.Errorf("after the summon: phase %v, view %q", m.phase, m.View())
	}
	send(m, exec(cmd)...)
	if m.phase != phaseReady || m.relay == nil {
		t.Fatalf("not attached: phase %v", m.phase)
	}
	return m, c
}

func TestSessionKeyMatchesRunner(t *testing.T) {
	if SessionKey != runner.ConciergeSession {
		t.Errorf("SessionKey %q, runner.ConciergeSession %q", SessionKey, runner.ConciergeSession)
	}
}

func TestTranscriptFromReplayAndLive(t *testing.T) {
	m, _ := attached(t)
	relay(m, api.RelayMessage{T: api.MsgReplay, Offset: 10, Frame: promptRecord(t, "Read .orch/instructions.md")})
	relay(m, api.RelayMessage{T: api.MsgReplay, Offset: 20, Frame: chunk("Hi! I'm the ")})
	relay(m, api.RelayMessage{T: api.MsgReplay, Offset: 30, Frame: chunk("concierge.")})
	relay(m, api.RelayMessage{T: api.MsgReplay, Offset: 40, Frame: toolCall("c1", "cat choices.json", "in_progress")})
	relay(m, api.RelayMessage{T: api.MsgReplay, Offset: 50, Frame: toolCall("c1", "", "completed")})
	if strings.Contains(m.View(), "· ready") {
		t.Errorf("ready before live: %q", m.View())
	}
	relay(m, api.RelayMessage{T: api.MsgLive})
	v := m.View()
	for _, want := range []string{"› Read .orch/instructions.md", "Hi! I'm the concierge.", "❯ cat choices.json · completed", "· ready"} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
	if strings.Count(v, "cat choices.json") != 1 {
		t.Errorf("tool call drawn twice:\n%s", v)
	}
	if m.offset != 50 {
		t.Errorf("offset %d, want 50", m.offset)
	}
}

func TestEnterSendsAndCtrlCCancelsThenQuits(t *testing.T) {
	m, c := attached(t)
	relay(m, api.RelayMessage{T: api.MsgLive})

	cmd := typeText(m, "a claude sandbox please")
	if m.input.value() != "" {
		t.Errorf("draft not cleared: %q", m.input.draft)
	}
	exec(cmd)
	if prompts, _ := c.relay.sent(); len(prompts) != 1 || prompts[0] != "a claude sandbox please" {
		t.Fatalf("prompts %q", prompts)
	}
	// The stream's record of the prompt is the one already shown.
	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 1, Frame: promptRecord(t, "a claude sandbox please")})
	relay(m, api.RelayMessage{T: api.MsgTurn, State: api.TurnRunning})
	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 2, Frame: chunk("Which model?")})
	if v := m.View(); strings.Count(v, "a claude sandbox please") != 1 || !strings.Contains(v, "working") {
		t.Errorf("view:\n%s", v)
	}

	// A second message while the turn runs is held back.
	exec(typeText(m, "and haiku"))
	if prompts, _ := c.relay.sent(); len(prompts) != 1 {
		t.Errorf("sent during a turn: %q", prompts)
	}
	if m.input.value() != "and haiku" {
		t.Errorf("draft lost: %q", m.input.draft)
	}

	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	for _, msg := range exec(cmd) {
		if _, ok := msg.(tea.QuitMsg); ok {
			t.Fatal("ctrl+c during a turn quit")
		}
		m.Update(msg)
	}
	if _, cancels := c.relay.sent(); cancels != 1 {
		t.Errorf("cancels %d, want 1", cancels)
	}
	relay(m, api.RelayMessage{T: api.MsgTurn, State: api.TurnIdle, StopReason: "cancelled"})
	if v := m.View(); !strings.Contains(v, "turn cancelled") || !strings.Contains(v, "· ready") {
		t.Errorf("after cancel:\n%s", v)
	}

	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if msgs := exec(cmd); len(msgs) != 1 || msgs[0] != (tea.QuitMsg{}) {
		t.Errorf("ctrl+c at an idle prompt: %v", msgs)
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	if msgs := exec(cmd); len(msgs) != 1 || msgs[0] != (tea.QuitMsg{}) {
		t.Errorf("ctrl+d: %v", msgs)
	}
}

func TestEscCancelsOnlyDuringATurn(t *testing.T) {
	m, c := attached(t)
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("draft")})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.input.draft != "" {
		t.Errorf("esc at idle kept the draft %q", m.input.draft)
	}
	relay(m, api.RelayMessage{T: api.MsgTurn, State: api.TurnRunning})
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	send(m, exec(cmd)...)
	if _, cancels := c.relay.sent(); cancels != 1 {
		t.Errorf("cancels %d, want 1", cancels)
	}
}

func TestUnavailablePromptIsRetried(t *testing.T) {
	old := promptRetry
	promptRetry = time.Millisecond
	defer func() { promptRetry = old }()
	m, c := attached(t)
	exec(typeText(m, "hello"))
	cmd := relay(m, api.RelayMessage{T: api.MsgError, Code: api.CodeUnavailable, Message: "not connected yet"})
	for _, msg := range exec(cmd) {
		_, next := m.Update(msg)
		exec(next)
	}
	if prompts, _ := c.relay.sent(); len(prompts) != 2 {
		t.Errorf("prompts %q, want the retry", prompts)
	}
	relay(m, api.RelayMessage{T: api.MsgError, Code: "busy", Message: "a turn is running"})
	if v := m.View(); !strings.Contains(v, "not sent: a turn is running") {
		t.Errorf("refusal not shown:\n%s", v)
	}
}

func TestSummonRefusedQuitsWithError(t *testing.T) {
	m := New(context.Background(), &fakeClient{})
	_, cmd := m.Update(summonedMsg{err: &api.StatusError{Status: http.StatusConflict, Msg: "concierge unavailable"}})
	if msgs := exec(cmd); len(msgs) != 1 || msgs[0] != (tea.QuitMsg{}) {
		t.Errorf("did not quit: %v", msgs)
	}
	if err := m.Err(); err == nil || !strings.Contains(err.Error(), "the concierge is unavailable: concierge unavailable") {
		t.Errorf("err %v", err)
	}
}

func TestAttachRetriesNotFound(t *testing.T) {
	old := attachRetry
	attachRetry = time.Millisecond
	defer func() { attachRetry = old }()
	c := &fakeClient{relay: newFakeRelay(), dialErrs: []error{&api.StatusError{Status: http.StatusNotFound}}}
	m := New(context.Background(), c)
	_, cmd := m.Update(summonedMsg{sid: SessionKey, existing: true})
	send(m, exec(cmd)...)
	if m.phase != phaseReady || len(c.dials) != 2 {
		t.Errorf("phase %v, dials %q", m.phase, c.dials)
	}
	if !strings.Contains(m.View(), "already running") {
		t.Errorf("view:\n%s", m.View())
	}

	c2 := &fakeClient{dialErrs: []error{&api.StatusError{Status: http.StatusConflict, Msg: "session has exited"}}}
	m = New(context.Background(), c2)
	_, cmd = m.Update(summonedMsg{sid: SessionKey})
	send(m, exec(cmd)...)
	if err := m.Err(); err == nil || !strings.Contains(err.Error(), "session has exited") {
		t.Errorf("err %v", err)
	}
}

func TestRelayDropReattachesAfterOffset(t *testing.T) {
	m, c := attached(t)
	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 42, Frame: chunk("x")})
	cmd := relay(m, api.RelayMessage{T: api.MsgEnded, Reason: api.EndedDaemonStopping})
	if m.phase != phaseAttaching {
		t.Fatalf("phase %v", m.phase)
	}
	send(m, exec(cmd)...)
	if m.phase != phaseReady || c.dials[len(c.dials)-1] != SessionKey+"|"+api.ReplayAfter(42) {
		t.Errorf("phase %v, dials %q", m.phase, c.dials)
	}

	relay(m, api.RelayMessage{T: api.MsgEnded, Reason: "exited"})
	if m.phase != phaseEnded || !strings.Contains(m.View(), "session has ended (exited)") {
		t.Errorf("phase %v, view:\n%s", m.phase, m.View())
	}
}

func TestSandboxesReported(t *testing.T) {
	m, _ := attached(t)
	m.sandboxes = nil
	m.noteSandboxes([]Sandbox{{Name: "ix-old", Kind: SandboxKind, Sandbox: "ix-old", Status: "running"}})
	if strings.Contains(m.View(), "ix-old") {
		t.Errorf("the baseline was reported:\n%s", m.View())
	}
	m.noteSandboxes([]Sandbox{
		{Name: "ix-old", Kind: SandboxKind, Sandbox: "ix-old", Status: "running"},
		{Name: "ix-demo", Kind: SandboxKind, Sandbox: "ix-demo", Status: "running", Cwd: "/src/demo"},
		{Name: "session-x", Kind: "session", Sandbox: "x", Status: "running"},
	})
	v := m.View()
	if !strings.Contains(v, "sandbox ix-demo is up: its terminal opened, ix-demo, in /src/demo") {
		t.Errorf("new sandbox not reported:\n%s", v)
	}
	if strings.Contains(v, "session-x") || strings.Contains(v, "ix-old") {
		t.Errorf("reported more than the new concierge sandbox:\n%s", v)
	}
	m.noteSandboxes([]Sandbox{{Name: "ix-demo", Kind: SandboxKind, Sandbox: "ix-demo", Status: "exited"}})
	if v := m.View(); !strings.Contains(v, "sbx rm ix-demo") {
		t.Errorf("closed tab not reported:\n%s", v)
	}
}

func TestViewScrolls(t *testing.T) {
	m, _ := attached(t)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 8})
	for i := range 20 {
		m.tr.status("line " + string(rune('a'+i)))
	}
	if v := m.View(); !strings.Contains(v, "line t") || strings.Contains(v, "line a") {
		t.Errorf("not at the bottom:\n%s", v)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	if v := m.View(); strings.Contains(v, "line t") || !strings.Contains(v, "more below") {
		t.Errorf("pgup:\n%s", v)
	}
	if n := strings.Count(m.View(), "\n"); n != 7 {
		t.Errorf("view is %d lines, want 8", n+1)
	}
	// The input stays right after the visible tail, the hint below it.
	rows := strings.Split(m.View(), "\n")
	if !strings.HasPrefix(rows[len(rows)-2], "› ") || !strings.Contains(rows[len(rows)-1], "more below") {
		t.Errorf("input not after the tail:\n%s", m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if v := m.View(); !strings.Contains(v, "line t") || strings.Contains(v, "more below") {
		t.Errorf("pgdown:\n%s", v)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if v := m.View(); strings.Contains(v, "line t") || !strings.Contains(v, "1 more below") {
		t.Errorf("up:\n%s", v)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if v := m.View(); !strings.Contains(v, "line t") || strings.Contains(v, "more below") {
		t.Errorf("down:\n%s", v)
	}
}

// A transcript shorter than the window is not padded: the input line
// follows its last line, and the key hint follows the input.
func TestViewInputFollowsShortTranscript(t *testing.T) {
	m, _ := attached(t)
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 1, Frame: toolCall("c1", "ls", "completed")})
	m.tr.status("the last message")
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("draft")})
	rows := strings.Split(m.View(), "\n")
	if len(rows) >= 30 {
		t.Errorf("view padded to %d rows:\n%s", len(rows), m.View())
	}
	for i, r := range rows {
		if strings.TrimSpace(r) == "" {
			t.Errorf("blank row %d:\n%s", i, m.View())
		}
	}
	n := len(rows)
	if !strings.Contains(rows[n-3], "the last message") || rows[n-2] != "› draft▏" || !strings.Contains(rows[n-1], "enter send") {
		t.Errorf("input not right after the last message:\n%s", m.View())
	}
}

// A transcript taller than the window shows its tail, and the tail, the
// input and the hint still fit the window.
func TestViewLongTranscriptFits(t *testing.T) {
	m, _ := attached(t)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 1, Frame: toolCall("c1", "ls", "completed")})
	for i := range 50 {
		m.tr.status(fmt.Sprintf("line %02d", i))
	}
	rows := strings.Split(m.View(), "\n")
	if len(rows) != 10 {
		t.Errorf("view is %d rows, want 10:\n%s", len(rows), m.View())
	}
	n := len(rows)
	if !strings.Contains(rows[n-3], "line 49") || !strings.HasPrefix(rows[n-2], "› ") || !strings.Contains(rows[n-1], "enter send") {
		t.Errorf("tail, input and hint:\n%s", m.View())
	}
}

// ctrl+t re-summons with the other placement, and the header shows it.
func TestPlacementToggle(t *testing.T) {
	m, c := attached(t)
	if v := m.View(); !strings.Contains(v, "terminals: default") || !strings.Contains(v, "ctrl+t tab/panel") {
		t.Errorf("view:\n%s", v)
	}
	ctrlT := tea.KeyMsg{Type: tea.KeyCtrlT}
	for _, want := range []terminal.Placement{terminal.PlacementTab, terminal.PlacementPanel, terminal.PlacementTab} {
		_, cmd := m.Update(ctrlT)
		if _, again := m.Update(ctrlT); again != nil {
			t.Error("a second ctrl+t while the first is on its way sent again")
		}
		send(m, exec(cmd)...)
		if m.placement != want || !strings.Contains(m.View(), "terminals: "+string(want)) || !strings.Contains(m.View(), "new sandbox terminals open in a "+string(want)) {
			t.Errorf("placement %q, want %q; view:\n%s", m.placement, want, m.View())
		}
	}
	if got := c.placements; len(got) != 3 || got[0] != terminal.PlacementTab || got[1] != terminal.PlacementPanel {
		t.Errorf("summoned with %q", got)
	}

	c.summonErr = &api.StatusError{Status: http.StatusBadRequest, Msg: "nope"}
	_, cmd := m.Update(ctrlT)
	send(m, exec(cmd)...)
	if m.placement != terminal.PlacementTab || !strings.Contains(m.View(), "placement not changed: nope") {
		t.Errorf("failed flip: placement %q; view:\n%s", m.placement, m.View())
	}

	relay(m, api.RelayMessage{T: api.MsgEnded, Reason: "exited"})
	if _, cmd := m.Update(ctrlT); cmd != nil {
		t.Error("ctrl+t summoned an ended concierge again")
	}
	m = New(context.Background(), c)
	if _, cmd := m.Update(ctrlT); cmd != nil {
		t.Error("ctrl+t before the summon answered")
	}
}

const spinUp = "spinning up the concierge in a local sandbox"

// spinnerRow is the index of the view's row holding the spinner, or -1.
func spinnerRow(m *Model) int {
	for i, r := range strings.Split(m.View(), "\n") {
		if strings.Contains(r, spinUp) || strings.Contains(r, "loading the concierge's conversation") {
			return i
		}
	}
	return -1
}

// The spinner shows from the start, through attaching, right above the
// input, and ticks advance its frame; the first agent output clears it.
func TestSpinnerUntilFirstOutput(t *testing.T) {
	c := &fakeClient{relay: newFakeRelay()}
	m := New(context.Background(), c)
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 10})
	if m.Init() == nil {
		t.Fatal("Init does not start the spinner")
	}
	if !strings.Contains(m.View(), spinnerFrames[0]+" "+spinUp) {
		t.Errorf("no spinner while summoning:\n%s", m.View())
	}
	_, cmd := m.Update(spinTick{})
	if cmd == nil || !strings.Contains(m.View(), spinnerFrames[1]+" "+spinUp) {
		t.Errorf("a tick did not advance the frame:\n%s", m.View())
	}
	for range len(spinnerFrames) {
		m.Update(spinTick{})
	}
	if !strings.Contains(m.View(), spinnerFrames[1]+" "+spinUp) {
		t.Errorf("frames do not cycle:\n%s", m.View())
	}

	_, cmd = m.Update(summonedMsg{sid: SessionKey})
	if strings.Contains(m.View(), "introduces itself") {
		t.Errorf("the summoned status line is still drawn:\n%s", m.View())
	}
	if spinnerRow(m) < 0 {
		t.Errorf("no spinner while attaching:\n%s", m.View())
	}
	send(m, exec(cmd)...)
	relay(m, api.RelayMessage{T: api.MsgLive})
	rows := strings.Split(m.View(), "\n")
	if i := spinnerRow(m); i < 0 || i != len(rows)-3 || !strings.HasPrefix(rows[i+1], "› ") {
		t.Errorf("spinner not right above the input once attached and live:\n%s", m.View())
	}
	// It fits the window with the rest.
	for i := range 20 {
		m.tr.status(fmt.Sprintf("line %02d", i))
	}
	if rows := strings.Split(m.View(), "\n"); len(rows) != 10 || !strings.Contains(rows[len(rows)-4], "line 19") {
		t.Errorf("view with the spinner is %d rows, want 10:\n%s", len(rows), m.View())
	}

	relay(m, api.RelayMessage{T: api.MsgFrame, Offset: 1, Frame: chunk("Hi! I'm the concierge.")})
	if spinnerRow(m) >= 0 || m.spinning {
		t.Errorf("spinner after the first chunk:\n%s", m.View())
	}
	if _, cmd := m.Update(spinTick{}); cmd != nil {
		t.Error("the spinner keeps ticking once cleared")
	}
	if strings.Count(m.View(), "\n") != 9 {
		t.Errorf("the cleared spinner's row not given back:\n%s", m.View())
	}
}

// Any first sign of the agent working clears it: a tool call, a prompt
// record, or the turn starting.
func TestSpinnerClearsOnAgentActivity(t *testing.T) {
	for name, r := range map[string]api.RelayMessage{
		"tool call": {T: api.MsgFrame, Offset: 1, Frame: toolCall("c1", "ls", "in_progress")},
		"prompt":    {T: api.MsgFrame, Offset: 1, Frame: promptRecord(t, "Read .orch/instructions.md")},
		"turn":      {T: api.MsgTurn, State: api.TurnRunning},
	} {
		m, _ := attached(t)
		relay(m, api.RelayMessage{T: api.MsgLive})
		if !m.spinning {
			t.Fatalf("%s: spinner cleared by the live marker of a new concierge", name)
		}
		relay(m, r)
		if spinnerRow(m) >= 0 {
			t.Errorf("%s: spinner still drawn:\n%s", name, m.View())
		}
	}
}

// Joining a running concierge, the spinner says so and clears once its
// conversation arrives: the replay, or the live marker of an empty one.
func TestSpinnerJoiningExisting(t *testing.T) {
	for name, r := range map[string]api.RelayMessage{
		"replay": {T: api.MsgReplay, Offset: 1, Frame: json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":{}}`)},
		"live":   {T: api.MsgLive},
	} {
		m := New(context.Background(), &fakeClient{relay: newFakeRelay()})
		_, cmd := m.Update(summonedMsg{sid: SessionKey, existing: true})
		if !strings.Contains(m.View(), "loading the concierge's conversation") {
			t.Errorf("%s: no joining spinner:\n%s", name, m.View())
		}
		send(m, exec(cmd)...)
		relay(m, r)
		if spinnerRow(m) >= 0 {
			t.Errorf("%s: spinner still drawn:\n%s", name, m.View())
		}
	}
}

// A failed summon or attach, or the session ending, clears it.
func TestSpinnerClearsOnFailure(t *testing.T) {
	m := New(context.Background(), &fakeClient{})
	m.Update(summonedMsg{err: &api.StatusError{Status: http.StatusConflict, Msg: "concierge unavailable"}})
	if spinnerRow(m) >= 0 {
		t.Errorf("spinner after a failed summon:\n%s", m.View())
	}

	m = New(context.Background(), &fakeClient{dialErrs: []error{&api.StatusError{Status: http.StatusConflict, Msg: "session has exited"}}})
	_, cmd := m.Update(summonedMsg{sid: SessionKey})
	send(m, exec(cmd)...)
	if m.Err() == nil || spinnerRow(m) >= 0 {
		t.Errorf("spinner after a failed attach (err %v):\n%s", m.Err(), m.View())
	}

	m, _ = attached(t)
	relay(m, api.RelayMessage{T: api.MsgEnded, Reason: "exited"})
	if spinnerRow(m) >= 0 {
		t.Errorf("spinner after the session ended:\n%s", m.View())
	}
}
