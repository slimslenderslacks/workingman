package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

var (
	wolfSender = postoffice.Sender{Agent: postoffice.AgentWolf, Sandbox: "wolf-sbx"}
	taskSender = postoffice.Sender{Agent: "task", Sandbox: "acp-task-other", Task: "other"}
)

// fakePromptConv is a SessionPromptConversation that records the prompts it
// is asked. Ask returns at once unless block is set, in which case it waits
// for a value on release.
type fakePromptConv struct {
	mu      sync.Mutex
	asks    []string
	opts    []int
	closed  bool
	events  chan acpchat.Event
	block   bool
	release chan struct{}
	askErr  error
}

func newFakePromptConv() *fakePromptConv {
	return &fakePromptConv{events: make(chan acpchat.Event, 16), release: make(chan struct{})}
}

func (c *fakePromptConv) Ask(ctx context.Context, text string, opts ...acpchat.AskOption) (string, error) {
	c.mu.Lock()
	c.asks = append(c.asks, text)
	c.opts = append(c.opts, len(opts))
	block, err := c.block, c.askErr
	c.mu.Unlock()
	if block {
		<-c.release
	}
	return "ok", err
}

func (c *fakePromptConv) Events() <-chan acpchat.Event { return c.events }

func (c *fakePromptConv) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fakePromptConv) state() ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.asks...), c.closed
}

// promptEnv is a daemon wired for session prompt tests: a sessions root, a
// post-office store, and an attach seam that hands out conv.
type promptEnv struct {
	d        *Daemon
	buf      *safeBuf
	sessions session.Store
	po       *postoffice.Store
	conv     *fakePromptConv

	mu        sync.Mutex
	attachN   int
	attachErr error
}

func newPromptEnv(t *testing.T, opts ...Option) *promptEnv {
	t.Helper()
	buf := &safeBuf{}
	root := filepath.Join(t.TempDir(), "sessions")
	opts = append([]Option{WithRunner(&runner.Runner{AcpLauncher: stubLauncher{}, SessionsRoot: root})}, opts...)
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	po, err := postoffice.Open(filepath.Join(t.TempDir(), "post-office"))
	if err != nil {
		t.Fatal(err)
	}
	e := &promptEnv{d: d, buf: buf, sessions: session.Store{Root: root}, po: po, conv: newFakePromptConv()}
	d.sessionPrompts.dir = po.Root
	d.sessionPrompts.poll = 10 * time.Millisecond
	d.sessionPrompts.attach = func(ctx context.Context, ref string, o acpchat.Options) (SessionPromptConversation, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.attachN++
		if o.CreateIfMissing {
			t.Errorf("attach with CreateIfMissing: a session prompt must adopt the existing ACP session")
		}
		if e.attachErr != nil {
			return nil, e.attachErr
		}
		return e.conv, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		close(e.conv.release)
		d.endHandlers()
	})
	return e
}

func (e *promptEnv) start() { e.d.beginSessionPrompts(e.d.ctx) }

func (e *promptEnv) attaches() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attachN
}

// writeSession writes session.json and creates agent.sock for id.
func (e *promptEnv) writeSession(t *testing.T, id string, kind agent.Kind, status session.Status, prompts int) {
	t.Helper()
	if err := e.sessions.Write(session.Session{
		ID: id, Kind: kind.String(), Status: status, PromptCount: prompts, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.sessions.SocketPath(id), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *promptEnv) setStatus(t *testing.T, id string, status session.Status, prompts int) {
	t.Helper()
	rec, err := e.sessions.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	rec.Status, rec.PromptCount = status, prompts
	if err := e.sessions.Write(rec); err != nil {
		t.Fatal(err)
	}
}

// track makes the daemon track a session named id, without priming it.
func (e *promptEnv) track(id string, kind agent.Kind) {
	e.d.sessionsMu.Lock()
	defer e.d.sessionsMu.Unlock()
	e.d.sessions["key-"+id] = sessionEntry{sess: newStubSession(id), kind: kind, startedAt: time.Now()}
}

// appendLog appends stream.log lines for id.
func (e *promptEnv) appendLog(t *testing.T, id string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(e.sessions.Dir(id), "stream.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(strings.TrimSuffix(l, "\n") + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

// promptLine is the bridge's record of a client's session/prompt with
// request id n.
func promptLine(n int) string {
	return string(acpclient.PromptRecordLine([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":"acp-1","prompt":[{"type":"text","text":"go"}]}}`+"\n", n))))
}

func answerLine(n int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"stopReason":"end_turn"}}`, n)
}

func errorLine(n int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"Authentication required"}}`, n)
}

// idleSession writes a tracked, running session whose opening turn ended.
func (e *promptEnv) idleSession(t *testing.T, id string, kind agent.Kind) {
	t.Helper()
	e.writeSession(t, id, kind, session.StatusRunning, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1))
	e.track(id, kind)
}

func (e *promptEnv) send(t *testing.T, from postoffice.Sender, target, body string) postoffice.Message {
	t.Helper()
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.SessionPromptKind, From: from, Recipient: postoffice.SessionRecipient(target), Body: body,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	return m
}

// outcome waits for msg's claim.
func (e *promptEnv) outcome(t *testing.T, msg string) postoffice.Resolution {
	t.Helper()
	var r postoffice.Resolution
	waitUntil(t, "claim on "+msg, func() bool {
		var ok bool
		r, ok, _ = e.po.Claimed(msg)
		return ok
	})
	return r
}

func (e *promptEnv) unclaimed(t *testing.T, msg string) {
	t.Helper()
	if r, ok, _ := e.po.Claimed(msg); ok {
		t.Fatalf("%s claimed %+v, want still open", msg, r)
	}
}

func (e *promptEnv) promptCount(t *testing.T, id string) int {
	t.Helper()
	rec, err := e.sessions.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	return rec.PromptCount
}

func (e *promptEnv) waitAudit(t *testing.T, want ...string) {
	t.Helper()
	waitUntil(t, strings.Join(want, " "), func() bool {
		for _, l := range strings.Split(e.buf.String(), "\n") {
			if containsAll(l, want...) {
				return true
			}
		}
		return false
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// TestSessionPromptDeliversToIdleSession: a prompt from the wolf to an idle,
// tracked session is claimed delivered, sent as the session's next turn with
// sender attribution, bumps prompt_count and is audited without its body;
// the attachment is closed at the end of the turn.
func TestSessionPromptDeliversToIdleSession(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-build-gdoc-sync-tool"
	e.idleSession(t, id, agent.TaskAgent)
	e.start()

	m := e.send(t, wolfSender, id, "please continue SECRET-BODY")
	r := e.outcome(t, m.ID)
	if r.Outcome != postoffice.OutcomeDelivered || r.Responder == nil || r.Responder.Kind != postoffice.ResponderDaemon {
		t.Fatalf("resolution = %+v, want delivered by the daemon", r)
	}
	waitUntil(t, "conversation closed", func() bool { _, closed := e.conv.state(); return closed })
	asks, _ := e.conv.state()
	if len(asks) != 1 || asks[0] != m.Body {
		t.Fatalf("asks = %q, want [%q]", asks, m.Body)
	}
	e.conv.mu.Lock()
	withMeta := e.conv.opts[0] > 0
	e.conv.mu.Unlock()
	if !withMeta {
		t.Error("prompt sent without the sender attribution _meta option")
	}
	if n := e.promptCount(t, id); n != 2 {
		t.Errorf("prompt_count = %d, want 2", n)
	}
	e.waitAudit(t, "session_prompt_queued", "target="+id, "msg="+m.ID)
	e.waitAudit(t, "session_prompt_injected", `sender=wolf`, "target="+id, "msg="+m.ID)
	if strings.Contains(e.buf.String(), "SECRET-BODY") {
		t.Errorf("audit log holds the prompt body:\n%s", e.buf.String())
	}
}

func TestSessionPromptMeta(t *testing.T) {
	meta := sessionPromptMeta(postoffice.Message{From: postoffice.Sender{Agent: postoffice.AgentWorkingman, Sandbox: postoffice.SandboxWorkingmanAgent}})
	if meta[acpclient.MetaSender] != "workingman agent" || meta[acpclient.MetaInjected] != true {
		t.Fatalf("meta = %v", meta)
	}
}

// TestSessionPromptPersistentUntracked: a known persistent kind need not be
// tracked by this daemon; extra senders from WithSessionPromptSenders are
// allowed.
func TestSessionPromptPersistentUntracked(t *testing.T) {
	e := newPromptEnv(t, WithSessionPromptSenders([]string{"review"}))
	const id = "wolf-main"
	e.writeSession(t, id, agent.WolfAgent, session.StatusRunning, 3)
	e.appendLog(t, id, promptLine(1), answerLine(1))
	e.start()

	m := e.send(t, postoffice.Sender{Agent: "review", Sandbox: "acp-review-x"}, id, "status?")
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeDelivered {
		t.Fatalf("resolution = %+v, want delivered", r)
	}
}

// TestSessionPromptRejections: routing and rejection rules. Each is claimed
// rejected at once, with the reason the sender sees, and never attached to.
func TestSessionPromptRejections(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T, e *promptEnv, id string)
		sender postoffice.Sender
		reason string
	}{
		{"unknown session", func(*testing.T, *promptEnv, string) {}, wolfSender, sessionPromptNotLive},
		{"ended session", func(t *testing.T, e *promptEnv, id string) {
			e.writeSession(t, id, agent.TaskAgent, session.StatusExited, 1)
			e.track(id, agent.TaskAgent)
		}, wolfSender, sessionPromptNotLive},
		{"failed session", func(t *testing.T, e *promptEnv, id string) {
			e.writeSession(t, id, agent.TaskAgent, session.StatusFailed, 1)
			e.track(id, agent.TaskAgent)
		}, wolfSender, sessionPromptNotLive},
		{"untracked task session", func(t *testing.T, e *promptEnv, id string) {
			e.writeSession(t, id, agent.TaskAgent, session.StatusRunning, 1)
		}, wolfSender, sessionPromptNotLive},
		{"no socket", func(t *testing.T, e *promptEnv, id string) {
			e.idleSession(t, id, agent.TaskAgent)
			_ = os.Remove(e.sessions.SocketPath(id))
		}, wolfSender, sessionPromptNotLive},
		{"sender not allowed", func(t *testing.T, e *promptEnv, id string) {
			e.idleSession(t, id, agent.TaskAgent)
		}, taskSender, sessionPromptNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromptEnv(t)
			const id = "task-alpha"
			tc.setup(t, e, id)
			e.start()
			m := e.send(t, tc.sender, id, "please continue")
			r := e.outcome(t, m.ID)
			if r.Outcome != postoffice.OutcomeRejected || r.Reason != tc.reason {
				t.Fatalf("resolution = %+v, want rejected %q", r, tc.reason)
			}
			e.waitAudit(t, "session_prompt_rejected", "target="+id, "msg="+m.ID, "reason=")
			if !strings.Contains(e.buf.String(), tc.reason) {
				t.Errorf("audit lacks reason %q:\n%s", tc.reason, e.buf.String())
			}
			if n := e.attaches(); n != 0 {
				t.Errorf("attached %d times, want 0", n)
			}
		})
	}
}

// TestSessionPromptMalformedRecipient: a session recipient with an invalid
// id (written past post-office's validation) is refused; since it cannot be
// claimed rejected, the request is answered "rejected: ...".
func TestSessionPromptMalformedRecipient(t *testing.T) {
	e := newPromptEnv(t)
	m, err := postoffice.NewMessage(postoffice.Draft{Kind: postoffice.KindRequest, From: wolfSender, Recipient: "session:ok", Body: "hi"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(mustJSON(t, m), `"session:ok"`, `"session:../etc"`, 1)
	if err := os.WriteFile(e.po.InboxPath(m.ID), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()
	r := e.outcome(t, m.ID)
	if r.Outcome != postoffice.OutcomeAnswered || r.Response != "rejected: "+sessionPromptMalformed {
		t.Fatalf("resolution = %+v, want answered %q", r, "rejected: "+sessionPromptMalformed)
	}
	e.waitAudit(t, "session_prompt_rejected", "msg="+m.ID, "reason=")
}

// TestSessionPromptQueuesMidTurnFIFO: prompts sent while the target is
// mid-turn are queued, not rejected, and delivered one at a time, in order,
// once the turn has ended.
func TestSessionPromptQueuesMidTurnFIFO(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.appendLog(t, id, promptLine(7)) // another client's turn, still running
	e.start()

	m1 := e.send(t, wolfSender, id, "first")
	e.waitAudit(t, "session_prompt_queued", "msg="+m1.ID, "ahead=0")
	m2 := e.send(t, postoffice.OperatorSender, id, "second")
	e.waitAudit(t, "session_prompt_queued", "msg="+m2.ID, "ahead=1")
	waitUntil(t, "attached", func() bool { return e.attaches() == 1 })

	time.Sleep(80 * time.Millisecond)
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Fatalf("delivered %q mid-turn", asks)
	}
	e.unclaimed(t, m1.ID)
	e.unclaimed(t, m2.ID)

	// The other client's turn ends.
	e.appendLog(t, id, answerLine(7))
	e.conv.events <- acpchat.Event{Kind: acpchat.EventTurnEnd, StopReason: "end_turn"}

	for _, m := range []postoffice.Message{m1, m2} {
		if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeDelivered {
			t.Fatalf("%s: resolution = %+v, want delivered", m.Body, r)
		}
	}
	waitUntil(t, "conversation closed", func() bool { _, closed := e.conv.state(); return closed })
	if asks, _ := e.conv.state(); strings.Join(asks, ",") != "first,second" {
		t.Fatalf("asks = %q, want first then second", asks)
	}
	if n := e.attaches(); n != 1 {
		t.Errorf("attached %d times, want once for the whole queue", n)
	}
	if n := e.promptCount(t, id); n != 3 {
		t.Errorf("prompt_count = %d, want 3", n)
	}
}

// TestSessionPromptWaitsForForeignTurn: a turn another client started that
// the attachment sees (assistant text, no end yet) holds delivery too, even
// when stream.log shows no open prompt.
func TestSessionPromptWaitsForForeignTurn(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.conv.events <- acpchat.Event{Kind: acpchat.EventText, Text: "working..."}
	e.start()

	m := e.send(t, wolfSender, id, "hello")
	waitUntil(t, "attached", func() bool { return e.attaches() == 1 })
	time.Sleep(80 * time.Millisecond)
	e.unclaimed(t, m.ID)

	e.conv.events <- acpchat.Event{Kind: acpchat.EventTurnEnd, StopReason: "end_turn"}
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeDelivered {
		t.Fatalf("resolution = %+v, want delivered", r)
	}
}

// TestSessionPromptWaitsForOpeningTurn: a session that has not been primed
// (prompt_count 0), or whose opening turn is still running, gets its queued
// prompt only after the opening turn has ended — an error answer (a stalled
// session) counts.
func TestSessionPromptWaitsForOpeningTurn(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.writeSession(t, id, agent.TaskAgent, session.StatusRunning, 0)
	e.track(id, agent.TaskAgent)
	e.start()

	m := e.send(t, wolfSender, id, "please continue")
	e.waitAudit(t, "session_prompt_queued", "msg="+m.ID)
	time.Sleep(60 * time.Millisecond)
	if n := e.attaches(); n != 0 {
		t.Fatalf("attached %d times before the session was primed", n)
	}

	// Primed: the opening prompt is claimed and sent, but not yet answered.
	e.setStatus(t, id, session.StatusRunning, 1)
	time.Sleep(40 * time.Millisecond)
	e.appendLog(t, id, promptLine(3))
	time.Sleep(60 * time.Millisecond)
	e.unclaimed(t, m.ID)

	e.appendLog(t, id, errorLine(3))
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeDelivered {
		t.Fatalf("resolution = %+v, want delivered", r)
	}
	waitUntil(t, "prompt_count 2", func() bool { return e.promptCount(t, id) == 2 })
}

// TestSessionPromptExpiresWhileQueued: a queued prompt whose expiry passes is
// expired by post-office's expirer and dropped from the queue, never sent.
func TestSessionPromptExpiresWhileQueued(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.appendLog(t, id, promptLine(9))
	e.start()

	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.SessionPromptKind, From: wolfSender, Recipient: postoffice.SessionRecipient(id), Body: "late",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Far enough out that the prompter queues it however late its scan comes
	// (one past expiry is skipped, never queued); the expirer then runs on a
	// clock past ExpiresAt, so it is expired while queued.
	m.ExpiresAt = time.Now().Add(time.Minute)
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	e.waitAudit(t, "session_prompt_queued", "msg="+m.ID)
	e.po.Now = func() time.Time { return m.ExpiresAt.Add(time.Second) }
	if _, err := e.po.Expire(); err != nil {
		t.Fatal(err)
	}
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeExpired {
		t.Fatalf("resolution = %+v, want expired", r)
	}
	e.waitAudit(t, "session_prompt_dropped", "msg="+m.ID, "outcome=expired")

	e.appendLog(t, id, answerLine(9))
	time.Sleep(60 * time.Millisecond)
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Fatalf("expired prompt delivered: %q", asks)
	}
}

// TestSessionPromptSessionEndsWhileQueued: every prompt still queued for a
// session that ends is rejected "session not live".
func TestSessionPromptSessionEndsWhileQueued(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.appendLog(t, id, promptLine(4))
	e.start()

	m1 := e.send(t, wolfSender, id, "one")
	m2 := e.send(t, wolfSender, id, "two")
	e.waitAudit(t, "session_prompt_queued", "msg="+m2.ID)

	e.setStatus(t, id, session.StatusExited, 1)
	for _, m := range []postoffice.Message{m1, m2} {
		if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeRejected || r.Reason != sessionPromptNotLive {
			t.Fatalf("resolution = %+v, want rejected %q", r, sessionPromptNotLive)
		}
	}
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Fatalf("delivered %q to an ended session", asks)
	}
}

// TestSessionPromptAttachGone: a session whose socket says it is gone at
// attach is not live.
func TestSessionPromptAttachGone(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.attachErr = fmt.Errorf("attach: %w", acpchat.ErrSessionGone)
	e.start()

	m := e.send(t, wolfSender, id, "hello")
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeRejected || r.Reason != sessionPromptNotLive {
		t.Fatalf("resolution = %+v, want rejected %q", r, sessionPromptNotLive)
	}
}

// TestSessionPromptTurnError: an injected turn that fails stays delivered
// (the prompt was written) and is audited as a turn error.
func TestSessionPromptTurnError(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	e.conv.askErr = errors.New("acpclient: session/prompt: Authentication required")
	e.start()

	m := e.send(t, wolfSender, id, "hello")
	if r := e.outcome(t, m.ID); r.Outcome != postoffice.OutcomeDelivered {
		t.Fatalf("resolution = %+v, want delivered", r)
	}
	e.waitAudit(t, "session_prompt_turn_error", "target="+id, "msg="+m.ID, "Authentication required")
}

// TestSessionPromptRestart: a daemon starting up takes the session prompts
// already open in the inbox, and leaves alone the ones already claimed.
func TestSessionPromptRestart(t *testing.T) {
	e := newPromptEnv(t)
	const id = "task-alpha"
	e.idleSession(t, id, agent.TaskAgent)
	done := e.send(t, wolfSender, id, "already delivered")
	if _, err := e.po.Claim(postoffice.DeliveredResolution(done.ID)); err != nil {
		t.Fatal(err)
	}
	open := e.send(t, wolfSender, id, "pending")
	e.start()

	if r := e.outcome(t, open.ID); r.Outcome != postoffice.OutcomeDelivered {
		t.Fatalf("resolution = %+v, want delivered", r)
	}
	waitUntil(t, "conversation closed", func() bool { _, closed := e.conv.state(); return closed })
	if asks, _ := e.conv.state(); len(asks) != 1 || asks[0] != "pending" {
		t.Fatalf("asks = %q, want only the pending prompt", asks)
	}
}

// TestTurnLog: stream.log bookkeeping of open turns.
func TestTurnLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.log")
	l := &turnLog{path: path, pending: map[string]int{}}
	if err := l.update(); err != nil || l.ended != 0 || l.open() != 0 {
		t.Fatalf("missing log: ended=%d open=%d err=%v", l.ended, l.open(), err)
	}
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(s)
		_ = f.Close()
		if err := l.update(); err != nil {
			t.Fatal(err)
		}
	}
	write(promptLine(1))
	if l.open() != 1 || l.ended != 0 {
		t.Fatalf("after prompt: open=%d ended=%d", l.open(), l.ended)
	}
	// Agent chatter and a session/new answer do not end it; half a line waits.
	write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1"}}` + "\n")
	write(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"acp-1"}}` + "\n")
	write(`{"jsonrpc":"2.0","id":1,"result":{"stopRea`)
	if l.open() != 1 {
		t.Fatalf("turn ended early: open=%d", l.open())
	}
	write(`son":"end_turn"}}` + "\n")
	if l.open() != 0 || l.ended != 1 {
		t.Fatalf("after answer: open=%d ended=%d", l.open(), l.ended)
	}
	// Two clients reusing id 2: one answer closes one.
	write(promptLine(2) + promptLine(2))
	write(errorLine(2) + "\n")
	if l.open() != 1 || l.ended != 2 {
		t.Fatalf("after one of two: open=%d ended=%d", l.open(), l.ended)
	}
	// An error for a request that is no prompt is not a turn end.
	write(errorLine(5) + "\n")
	if l.ended != 2 {
		t.Fatalf("unrelated error counted: ended=%d", l.ended)
	}
	// A truncated log is read again from the start.
	if err := os.WriteFile(path, []byte(answerLine(8)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.update(); err != nil || l.open() != 0 || l.ended != 1 {
		t.Fatalf("after truncation: open=%d ended=%d err=%v", l.open(), l.ended, err)
	}
}
