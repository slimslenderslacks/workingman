package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

var ixSender = postoffice.Sender{Agent: postoffice.AgentInteractive, Sandbox: "ix-foo"}

// newNudgeEnv is a promptEnv with the concierge feature on and no minimum
// gap between nudges.
func newNudgeEnv(t *testing.T) *promptEnv {
	t.Helper()
	e := newPromptEnv(t)
	e.d.concierge = &conciergeAgent{}
	e.d.sessionPrompts.nudgeGap = time.Millisecond
	return e
}

// summonConcierge writes a running concierge session with prompts prompts
// and tracks it under the concierge's session key, as SummonConcierge does.
func (e *promptEnv) summonConcierge(t *testing.T, prompts int) {
	t.Helper()
	e.writeSession(t, runner.ConciergeSession, agent.ConciergeAgent, session.StatusRunning, prompts)
	e.d.sessionsMu.Lock()
	defer e.d.sessionsMu.Unlock()
	e.d.sessions[conciergeSessionKey] = sessionEntry{
		sess: newStubSession(runner.ConciergeSession), kind: agent.ConciergeAgent, startedAt: time.Now(),
	}
}

// startWorkingman writes a running workingman agent session with prompts
// prompts and tracks it under the workingman agent's session key, as its
// supervisor does.
func (e *promptEnv) startWorkingman(t *testing.T, prompts int) {
	t.Helper()
	e.d.workingman = &workingmanAgent{}
	e.writeSession(t, runner.WorkingmanAgentSession, agent.WorkingmanAgent, session.StatusRunning, prompts)
	e.d.sessionsMu.Lock()
	defer e.d.sessionsMu.Unlock()
	e.d.sessions[workingmanSessionKey] = sessionEntry{
		sess: newStubSession(runner.WorkingmanAgentSession), kind: agent.WorkingmanAgent, startedAt: time.Now(),
	}
}

// mail puts a notification for the concierge into the inbox.
func (e *promptEnv) mail(t *testing.T, from postoffice.Sender, body string) postoffice.Message {
	t.Helper()
	return e.mailTo(t, mcpserver.RecipientConcierge, from, body)
}

// mailTo puts a notification for recipient into the inbox.
func (e *promptEnv) mailTo(t *testing.T, recipient string, from postoffice.Sender, body string) postoffice.Message {
	t.Helper()
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.KindNotification, From: from, Recipient: recipient, Body: body,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (e *promptEnv) asks() []string {
	asks, _ := e.conv.state()
	return asks
}

func (e *promptEnv) count(event string) int {
	return strings.Count(e.buf.String(), event)
}

// endTurn ends the open turn n, in stream.log and on the attachment.
func (e *promptEnv) endTurn(t *testing.T, id string, n int) {
	t.Helper()
	e.appendLog(t, id, answerLine(n))
	e.conv.events <- acpchat.Event{Kind: acpchat.EventTurnEnd, StopReason: "end_turn"}
}

// TestConciergeNudgeWaitsForOpeningTurn: mail for the concierge during its
// opening turn queues one nudge, sent after the turn ends, as post-office,
// with the count and sender and without the body.
func TestConciergeNudgeWaitsForOpeningTurn(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1)) // the opening turn, running
	e.start()

	e.mail(t, ixSender, "SECRET-BODY")
	e.waitAudit(t, "concierge_nudge_queued", "target="+id, "new=1", "answered=0", `from="interactive ix-foo"`)
	time.Sleep(80 * time.Millisecond)
	if asks := e.asks(); len(asks) != 0 {
		t.Fatalf("nudged during the opening turn: %q", asks)
	}

	e.endTurn(t, id, 1)
	e.waitAudit(t, "concierge_nudge_sent", "target="+id)
	asks := e.asks()
	want := "You have 1 new post-office message(s) (from interactive ix-foo): call next_message"
	if len(asks) != 1 || !strings.HasPrefix(asks[0], want) {
		t.Fatalf("asks = %q, want one starting %q", asks, want)
	}
	if n := e.promptCount(t, id); n != 2 {
		t.Errorf("prompt_count = %d, want 2", n)
	}
	if strings.Contains(e.buf.String(), "SECRET-BODY") || strings.Contains(asks[0], "SECRET-BODY") {
		t.Errorf("body leaked: audit\n%s\nask %q", e.buf.String(), asks[0])
	}
}

// TestConciergeNudgeCoalesces: two arrivals during a busy turn give exactly
// one nudge, counting both; mail it was nudged about does not nudge again.
func TestConciergeNudgeCoalesces(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1), promptLine(2)) // a human's turn
	e.start()

	e.mail(t, ixSender, "one")
	e.waitAudit(t, "concierge_nudge_queued", "new=1")
	e.mail(t, postoffice.Sender{Agent: "task", Sandbox: "acp-task-x", Task: "fix-ci"}, "two")
	time.Sleep(80 * time.Millisecond)

	e.endTurn(t, id, 2)
	e.waitAudit(t, "concierge_nudge_sent")
	time.Sleep(100 * time.Millisecond)
	asks := e.asks()
	if len(asks) != 1 || !strings.Contains(asks[0], "2 new post-office message(s) (from interactive ix-foo, task fix-ci)") {
		t.Fatalf("asks = %q, want one nudge for both", asks)
	}
	if n := e.count("concierge_nudge_queued"); n != 1 {
		t.Errorf("queued %d nudges, want 1:\n%s", n, e.buf.String())
	}
}

// TestConciergeNudgeDroppedWhenTaken: a queued nudge whose mail the concierge
// received meanwhile is dropped, not sent.
func TestConciergeNudgeDroppedWhenTaken(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1), promptLine(2))
	e.start()

	m := e.mail(t, ixSender, "one")
	e.waitAudit(t, "concierge_nudge_queued")
	if _, err := e.po.MarkReceived(m.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.endTurn(t, id, 2)
	e.waitAudit(t, "concierge_nudge_dropped", "target="+id, "reason=")
	if !strings.Contains(e.buf.String(), nudgeNothingNew) {
		t.Errorf("audit lacks %q:\n%s", nudgeNothingNew, e.buf.String())
	}
	time.Sleep(60 * time.Millisecond)
	if asks := e.asks(); len(asks) != 0 {
		t.Fatalf("asks = %q, want none", asks)
	}
}

// TestConciergeNudgeNotSummoned: mail waits while no concierge runs, and
// nudges once after the summon.
func TestConciergeNudgeNotSummoned(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.start()

	e.mail(t, ixSender, "one")
	time.Sleep(80 * time.Millisecond)
	if n := e.count("concierge_nudge"); n != 0 || e.attaches() != 0 {
		t.Fatalf("nudged with no concierge: attaches=%d\n%s", e.attaches(), e.buf.String())
	}

	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1))
	e.waitAudit(t, "concierge_nudge_sent")
	time.Sleep(100 * time.Millisecond)
	if asks := e.asks(); len(asks) != 1 {
		t.Fatalf("asks = %q, want one nudge", asks)
	}
}

// TestConciergeNudgeAnsweredRequest: a request of the concierge's that is
// answered nudges once.
func TestConciergeNudgeAnsweredRequest(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1))
	e.start()

	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.KindRequest, From: postoffice.Sender{Agent: agent.ConciergeAgent.String(), Sandbox: runner.ConciergeSandbox},
		Recipient: "ix-foo", Body: "what schedule?",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if n := e.count("concierge_nudge"); n != 0 {
		t.Fatalf("nudged about an open request of its own:\n%s", e.buf.String())
	}
	if _, err := e.po.Claim(postoffice.Resolution{ID: m.ID, Outcome: postoffice.OutcomeAnswered, Response: "daily"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.po.Finalize(m.ID); err != nil {
		t.Fatal(err)
	}
	e.waitAudit(t, "concierge_nudge_queued", "new=0", "answered=1")
	e.waitAudit(t, "concierge_nudge_sent")
	time.Sleep(100 * time.Millisecond)
	asks := e.asks()
	if len(asks) != 1 || !strings.HasPrefix(asks[0], "You have 1 answered request of yours (to ix-foo): ") {
		t.Fatalf("asks = %q, want one nudge for the answer", asks)
	}
}

// TestConciergeNudgeAfterSessionPrompts: session prompts queued for the
// concierge are delivered before the nudge.
func TestConciergeNudgeAfterSessionPrompts(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1), promptLine(2))
	e.start()

	e.mail(t, ixSender, "one")
	e.waitAudit(t, "concierge_nudge_queued")
	p := e.send(t, wolfSender, id, "from the wolf")
	e.waitAudit(t, "session_prompt_queued", "msg="+p.ID)

	e.endTurn(t, id, 2)
	e.waitAudit(t, "concierge_nudge_sent")
	asks := e.asks()
	if len(asks) != 2 || asks[0] != "from the wolf" || !strings.HasPrefix(asks[1], "You have 1 new") {
		t.Fatalf("asks = %q, want the session prompt, then the nudge", asks)
	}
}

// TestConciergeNudgeDeadSession: a nudge for a concierge that ends while it
// waits is dropped "not live".
func TestConciergeNudgeDeadSession(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.ConciergeSession
	e.summonConcierge(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1), promptLine(2))
	e.start()

	e.mail(t, ixSender, "one")
	e.waitAudit(t, "concierge_nudge_queued")
	e.setStatus(t, id, session.StatusExited, 1)
	e.waitAudit(t, "concierge_nudge_dropped", "target="+id, "reason=")
	if !strings.Contains(e.buf.String(), nudgeNotLive) {
		t.Errorf("audit lacks %q:\n%s", nudgeNotLive, e.buf.String())
	}
}

// TestWorkingmanNudgeAfterTurn: mail for the workingman agent that arrives
// during a turn nudges it once that turn ends, under its own audit prefix; the
// concierge, not summoned, is not nudged.
func TestWorkingmanNudgeAfterTurn(t *testing.T) {
	e := newNudgeEnv(t)
	const id = runner.WorkingmanAgentSession
	e.startWorkingman(t, 1)
	e.appendLog(t, id, promptLine(1), answerLine(1), promptLine(2)) // the operator's turn
	e.start()

	task := postoffice.Sender{Agent: "task", Sandbox: "acp-task-x", Task: "fix-ci"}
	e.mailTo(t, mcpserver.RecipientWorkingmanAgent, task, "SECRET-BODY")
	e.waitAudit(t, "workingman_nudge_queued", "target="+id, "new=1", "answered=0", `from="task fix-ci"`)
	time.Sleep(80 * time.Millisecond)
	if asks := e.asks(); len(asks) != 0 {
		t.Fatalf("nudged mid-turn: %q", asks)
	}

	e.endTurn(t, id, 2)
	e.waitAudit(t, "workingman_nudge_sent", "target="+id)
	asks := e.asks()
	want := "You have 1 new post-office message(s) (from task fix-ci): call next_message"
	if len(asks) != 1 || !strings.HasPrefix(asks[0], want) {
		t.Fatalf("asks = %q, want one starting %q", asks, want)
	}
	if strings.Contains(e.buf.String(), "SECRET-BODY") || strings.Contains(asks[0], "SECRET-BODY") {
		t.Errorf("body leaked: audit\n%s\nask %q", e.buf.String(), asks[0])
	}
	if n := e.count("concierge_nudge"); n != 0 {
		t.Errorf("concierge nudged:\n%s", e.buf.String())
	}
}

// TestNudgeRecipientsApart: with both recipients live, mail for one nudges
// only that one, and each one's answered requests are its own.
func TestNudgeRecipientsApart(t *testing.T) {
	e := newNudgeEnv(t)
	e.summonConcierge(t, 1)
	e.appendLog(t, runner.ConciergeSession, promptLine(1), answerLine(1))
	e.startWorkingman(t, 1)
	e.appendLog(t, runner.WorkingmanAgentSession, promptLine(1), answerLine(1))
	e.start()

	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.KindRequest, From: postoffice.Sender{Agent: agent.WorkingmanAgent.String(), Sandbox: runner.WorkingmanAgentSandbox},
		Body: "may I?",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	if _, err := e.po.Claim(postoffice.Resolution{ID: m.ID, Outcome: postoffice.OutcomeAnswered, Response: "yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.po.Finalize(m.ID); err != nil {
		t.Fatal(err)
	}
	e.waitAudit(t, "workingman_nudge_queued", "target="+runner.WorkingmanAgentSession, "new=0", "answered=1")
	e.waitAudit(t, "workingman_nudge_sent")

	e.mail(t, ixSender, "one")
	e.waitAudit(t, "concierge_nudge_queued", "target="+runner.ConciergeSession, "new=1", "answered=0")
	e.waitAudit(t, "concierge_nudge_sent")
	time.Sleep(100 * time.Millisecond)
	if n, w := e.count("concierge_nudge_queued"), e.count("workingman_nudge_queued"); n != 1 || w != 1 {
		t.Errorf("queued concierge=%d workingman=%d, want 1 each:\n%s", n, w, e.buf.String())
	}
}

func TestNudgeText(t *testing.T) {
	var mail []postoffice.Message
	for _, s := range []string{"ix-a", "ix-b", "ix-a", "ix-c", "ix-d", "ix-e", "ix-f"} {
		mail = append(mail, postoffice.Message{From: postoffice.Sender{Agent: postoffice.AgentInteractive, Sandbox: s}})
	}
	answered := []postoffice.DoneRecord{{Message: postoffice.Message{Recipient: "ix-a"}}, {Message: postoffice.Message{Recipient: "ix-b"}}}
	got := nudgeText(mail, answered)
	want := "You have 7 new post-office message(s) (from interactive ix-a, interactive ix-b, interactive ix-c, interactive ix-d, interactive ix-e, …)" +
		" and 2 answered requests of yours (to ix-a, ix-b): call next_message with timeout_seconds 0 until it returns empty, check_response for your open requests, handle them, then end your turn."
	if got != want {
		t.Fatalf("text =\n%s\nwant\n%s", got, want)
	}
}
