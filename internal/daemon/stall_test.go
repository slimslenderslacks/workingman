package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/session"
)

func TestClassifyTurnError(t *testing.T) {
	cases := []struct {
		err    string
		reason string // "" means not a stall
	}{
		{"acpclient: session/prompt: Authentication required", stallReasonAuth},
		{"API Error: 401 Token Expired", stallReasonAuth},
		{`API Error: 401 {"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired"}}`, stallReasonAuth},
		{"acpclient: session/prompt: Invalid API key · Please run /login", stallReasonAuth},
		{"Unauthorized", stallReasonAuth},
		{"API Error: 500 Internal server error", stallReasonAPIError},
		{"API Error: 503", stallReasonAPIError},
		{"acpclient: session/prompt: 502 Bad Gateway", stallReasonAPIError},
		{`API Error: {"type":"error","error":{"type":"api_error","message":"Internal server error"}}`, stallReasonAPIError},
		{`API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, stallReasonOverloaded},
		{"API Error: Overloaded", stallReasonOverloaded},
		{"API Error: 429 rate_limit_error", stallReasonRateLimit},
		{"Claude AI usage limit reached; rate limit exceeded", stallReasonRateLimit},
		{"429 Too Many Requests", stallReasonRateLimit},

		{"acpchat: connection lost mid-turn: acpclient: connection closed", ""},
		{"acpclient: session/prompt: Internal error: tool crashed", ""},
		{"acpclient: session/prompt: invalid params", ""},
		{"session task-alpha-4012 failed", ""}, // a 401 inside a word is not a status
		{"exit status 5001", ""},
	}
	for _, c := range cases {
		reason, ok := classifyTurnError(errors.New(c.err))
		if ok != (c.reason != "") || reason != c.reason {
			t.Errorf("classifyTurnError(%q) = %q, %v; want %q, %v", c.err, reason, ok, c.reason, c.reason != "")
		}
	}
	if reason, ok := classifyTurnError(nil); ok || reason != "" {
		t.Errorf("classifyTurnError(nil) = %q, %v; want not a stall", reason, ok)
	}
	if _, ok := classifyTurnError(fmt.Errorf("wrapped: %w", errors.New("API Error: 401 Token Expired"))); !ok {
		t.Error("a wrapped auth error is not classified")
	}
}

// startStalled tracks a running task session whose opening turn fails with
// askErr, and waits until the primer is past the turn: subscribed to Events
// (stalled) or disconnected (not).
func startStalled(t *testing.T, e *primeEnv, id string, askErr error) {
	t.Helper()
	e.conv.askErr = askErr
	e.writeSession(t, id, agent.TaskAgent, session.StatusRunning, 0)
	s := newStubSession(id)
	t.Cleanup(func() { s.Close() })
	if !e.d.trackSession(taskSessionKey(filepath.Join(t.TempDir(), "ws", "project.yaml"), "build"), s, agent.TaskAgent, "build", nil) {
		t.Fatal("trackSession returned false")
	}
	waitUntil(t, "the opening turn to end", func() bool {
		select {
		case <-e.conv.subscribed:
			return true
		case <-e.conv.done:
			return true
		default:
			return false
		}
	})
}

func (e *primeEnv) closed() bool { _, c := e.conv.state(); return c }

// TestPrimeHoldsStalledSessionUntilResumed: an opening turn that fails with an
// auth error leaves the primer attached and the session marked stalled; a
// resume turn that fails again keeps it so, and one that ends normally
// releases it.
func TestPrimeHoldsStalledSessionUntilResumed(t *testing.T) {
	e := newPrimeEnv(t)
	const id = "task-ws-build"
	startStalled(t, e, id, errors.New("acpclient: session/prompt: Authentication required"))

	time.Sleep(30 * time.Millisecond)
	if e.closed() {
		t.Fatal("primer disconnected a stalled session")
	}
	info, ok := e.d.SessionStalled(id)
	if !ok {
		t.Fatal("SessionStalled = false, want true")
	}
	if info.Reason != stallReasonAuth || !strings.Contains(info.Err, "Authentication required") {
		t.Errorf("StallInfo = %+v, want reason auth with the turn error", info)
	}
	if got := info.Until.Sub(info.At); got != defaultStallGrace {
		t.Errorf("hold = %s, want the default %s", got, defaultStallGrace)
	}
	if !strings.Contains(e.buf.String(), "session_stalled") {
		t.Errorf("audit missing session_stalled:\n%s", e.buf.String())
	}

	// Text from another client's turn, then that turn failing again.
	e.conv.send(t, acpchat.Event{Kind: acpchat.EventText, Text: "continuing"})
	e.conv.send(t, acpchat.Event{Kind: acpchat.EventTurnEnd, StopReason: "error"})
	waitUntil(t, "session_stall_turn_failed", func() bool { return strings.Contains(e.buf.String(), "session_stall_turn_failed") })
	if e.closed() {
		t.Fatal("primer released after a failed resume turn")
	}
	if again, ok := e.d.SessionStalled(id); !ok || !again.Until.After(info.Until) {
		t.Errorf("after a failed resume: SessionStalled = %+v, %v; want still stalled with a later Until", again, ok)
	}

	e.conv.send(t, acpchat.Event{Kind: acpchat.EventTurnEnd, StopReason: "end_turn"})
	waitUntil(t, "release after the resume turn", e.closed)
	e.d.endHandlers()
	if _, ok := e.d.SessionStalled(id); ok {
		t.Error("still stalled after a resume turn ended normally")
	}
	if !strings.Contains(e.buf.String(), "session_unstalled") || !strings.Contains(e.buf.String(), "why=resumed") {
		t.Errorf("audit missing session_unstalled why=resumed:\n%s", e.buf.String())
	}
}

// TestPrimeStallExpires: nobody resumes, so the primer lets go once the grace
// period is over.
func TestPrimeStallExpires(t *testing.T) {
	e := newPrimeEnv(t)
	e.d.stallGrace = 50 * time.Millisecond
	const id = "task-ws-expire"
	startStalled(t, e, id, errors.New("API Error: 529 overloaded_error"))

	waitUntil(t, "release at the end of the grace period", e.closed)
	e.d.endHandlers()
	if _, ok := e.d.SessionStalled(id); ok {
		t.Error("still stalled after the grace period")
	}
	out := e.buf.String()
	if !strings.Contains(out, "session_stalled") || !strings.Contains(out, "reason=overloaded") {
		t.Errorf("audit missing session_stalled reason=overloaded:\n%s", out)
	}
	if !strings.Contains(out, "session_stall_expired") {
		t.Errorf("audit missing session_stall_expired:\n%s", out)
	}
}

// TestPrimeStallReleasedWhenSessionGone: the session ends while held.
func TestPrimeStallReleasedWhenSessionGone(t *testing.T) {
	e := newPrimeEnv(t)
	const id = "task-ws-gone"
	startStalled(t, e, id, errors.New("API Error: 401 Token Expired"))

	e.conv.send(t, acpchat.Event{Kind: acpchat.EventGone, Err: acpchat.ErrSessionGone})
	waitUntil(t, "release once the session is gone", e.closed)
	e.d.endHandlers()
	if _, ok := e.d.SessionStalled(id); ok {
		t.Error("still stalled after the session ended")
	}
	if !strings.Contains(e.buf.String(), "why=session_gone") {
		t.Errorf("audit missing session_unstalled why=session_gone:\n%s", e.buf.String())
	}
}

// TestPrimeStallReleasedOnDaemonStop: shutdown does not wait out the grace
// period.
func TestPrimeStallReleasedOnDaemonStop(t *testing.T) {
	e := newPrimeEnv(t)
	const id = "task-ws-stop"
	startStalled(t, e, id, errors.New("API Error: 401 Token Expired"))

	e.cancel()
	done := make(chan struct{})
	go func() { e.d.endHandlers(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited on a stalled session")
	}
	if !e.closed() {
		t.Error("primer still attached after the daemon stopped")
	}
	if _, ok := e.d.SessionStalled(id); ok {
		t.Error("still stalled after the daemon stopped")
	}
}

// TestPrimeOtherTurnErrorDisconnects: an error that is not auth/API keeps the
// plain end-of-turn disconnect.
func TestPrimeOtherTurnErrorDisconnects(t *testing.T) {
	e := newPrimeEnv(t)
	const id = "task-ws-other"
	startStalled(t, e, id, errors.New("acpchat: connection lost mid-turn: acpclient: connection closed"))

	waitUntil(t, "end-of-turn disconnect", e.closed)
	e.d.endHandlers()
	select {
	case <-e.conv.subscribed:
		t.Error("primer watched Events after a non-stall error")
	default:
	}
	out := e.buf.String()
	if !strings.Contains(out, "session_prime_turn_error") {
		t.Errorf("audit missing session_prime_turn_error:\n%s", out)
	}
	if strings.Contains(out, "session_stalled") {
		t.Errorf("a non-stall error was logged as session_stalled:\n%s", out)
	}
}

// TestSnapshotShowsStalledSession: the snapshot carries the stall in JSON and
// text, and only for the stalled session.
func TestSnapshotShowsStalledSession(t *testing.T) {
	e := newPrimeEnv(t)
	const id = "task-ws-snap"
	startStalled(t, e, id, errors.New("API Error: 401 Token Expired"))

	snap := e.d.Snapshot()
	var got *SessionSnapshot
	for i := range snap.Sessions {
		if snap.Sessions[i].ACP != nil && snap.Sessions[i].ACP.SessionID == id {
			got = &snap.Sessions[i]
		}
	}
	if got == nil {
		t.Fatalf("session %s not in snapshot: %+v", id, snap.Sessions)
	}
	if !got.Stalled || got.StalledReason != stallReasonAuth || got.StalledAt == nil || got.StalledUntil == nil ||
		!strings.Contains(got.StalledError, "Token Expired") {
		t.Errorf("stalled fields = %v %q %q %v %v", got.Stalled, got.StalledReason, got.StalledError, got.StalledAt, got.StalledUntil)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"stalled":true`, `"stalled_reason":"auth"`, `"stalled_at":`, `"stalled_until":`} {
		if !bytes.Contains(raw, []byte(k)) {
			t.Errorf("JSON missing %s: %s", k, raw)
		}
	}

	var text bytes.Buffer
	if err := snap.WriteText(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "STALLED(auth since ") {
		t.Errorf("text missing STALLED(auth ...):\n%s", text.String())
	}

	// A session that is not stalled says so, without the detail fields.
	raw, err = json.Marshal(SessionSnapshot{Kind: "task"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"stalled":false`)) || bytes.Contains(raw, []byte(`stalled_`)) {
		t.Errorf("unstalled session JSON = %s", raw)
	}
}

// TestReaperSparesStalledSession: the idle timeout does not reap a session
// the primer is holding for a resume turn.
func TestReaperSparesStalledSession(t *testing.T) {
	e := newPrimeEnv(t)
	e.d.sessionIdleTimeout = time.Millisecond
	const id = "task-ws-reap"
	entry := sessionEntry{sess: newStubSession(id), kind: agent.TaskAgent, startedAt: time.Now().Add(-time.Hour)}
	key := filepath.Join(t.TempDir(), "ws", "project.yaml")

	if v := e.d.strandedVerdict(key, entry); !v.reap || v.cause != reapCauseIdleTimeout {
		t.Fatalf("verdict = %+v, want an idle-timeout reap", v)
	}
	e.d.stalls.set(id, StallInfo{Reason: stallReasonAuth, At: time.Now(), Until: time.Now().Add(time.Hour)})
	if v := e.d.strandedVerdict(key, entry); v.reap {
		t.Errorf("verdict = %+v for a stalled session, want no reap", v)
	}
}
