package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/session"
)

// fakeACPConn is an in-memory acpConn: Connect/Prompt push lifecycle and stream
// events onto an Events() channel, and Close closes it so the watcher's pump
// drains. It stands in for a real acpclient.Client over a socket.
type fakeACPConn struct {
	events     chan acpclient.Event
	connectErr error
	// connectBlocks simulates a wedged agent: Connect ignores its inputs and
	// blocks until its context is cancelled, then returns ctx.Err(). It models a
	// claude-acp-client that accepts the socket but never answers the ACP
	// handshake — the case acpHandshakeTimeout exists to bound.
	connectBlocks bool
	// promptBlocks simulates a turn that goes silent without ending: Prompt emits
	// no events and blocks until its context is cancelled, then returns ctx.Err().
	// It models the agent that finished (or wedged) without ending its turn — the
	// case acpTurnIdleTimeout exists to bound.
	promptBlocks bool

	mu          sync.Mutex
	closed      bool
	connectCWD  string
	adopted     string
	promptsSent []string
}

func newFakeACPConn() *fakeACPConn {
	return &fakeACPConn{events: make(chan acpclient.Event, 16)}
}

func (f *fakeACPConn) Connect(ctx context.Context, cwd string) error {
	if f.connectBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.connectErr != nil {
		return f.connectErr
	}
	f.mu.Lock()
	f.connectCWD = cwd
	f.mu.Unlock()
	f.events <- acpclient.Event{State: acpclient.StateConnected}
	return nil
}

// Adopt joins an existing ACP session, as the real client does: no wire
// traffic, just the StateConnected event.
func (f *fakeACPConn) Adopt(sessionID string) error {
	f.mu.Lock()
	f.adopted = sessionID
	f.mu.Unlock()
	f.events <- acpclient.Event{State: acpclient.StateConnected}
	return nil
}

func (f *fakeACPConn) Prompt(ctx context.Context, text string) (string, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return "", acpclient.ErrConnectionClosed // like the real client on a dropped connection
	}
	f.promptsSent = append(f.promptsSent, text)
	f.mu.Unlock()
	if f.promptBlocks {
		<-ctx.Done() // turn never ends on its own; emits no activity
		return "", ctx.Err()
	}
	f.events <- acpclient.Event{State: acpclient.StateStreaming}
	f.events <- acpclient.Event{State: acpclient.StateStreaming, Text: "hi from agent"}
	f.events <- acpclient.Event{State: acpclient.StateCompleted, StopReason: "end_turn"}
	return "end_turn", nil
}

func (f *fakeACPConn) Events() <-chan acpclient.Event { return f.events }

// numPrompts reports how many prompts this conn has received, under the lock.
func (f *fakeACPConn) numPrompts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.promptsSent)
}

func (f *fakeACPConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	return nil
}

// aliveProbe is a sandboxProbe that always reports the sandbox is up, so tests
// exercising the connection paths aren't short-circuited by the liveness check.
func aliveProbe(_ context.Context, _ string) (bool, error) { return true, nil }

// writeRunningSession persists a StatusRunning session.json under root so the
// watcher discovers it.
func writeRunningSession(t *testing.T, root, id string) session.Store {
	t.Helper()
	store := session.Store{Root: root}
	rec := session.Session{
		ID:          id,
		SandboxName: id,
		Status:      session.StatusRunning,
		CreatedAt:   time.Now(),
		SocketPath:  store.SocketPath(id),
		Workspaces:  []string{"/work/" + id},
	}
	if err := store.Write(rec); err != nil {
		t.Fatalf("write session %s: %v", id, err)
	}
	return store
}

func TestWatchDiscoversSessionAndStreamsTranscript(t *testing.T) {
	root := t.TempDir()
	writeRunningSession(t, root, "task-one")

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)

	// Collect events until we've seen the added tab, the prompt, and the
	// completed stream event.
	var (
		sawAdded, sawPrompt, sawCompleted bool
		gotPromptText                     string
	)
	deadline := time.After(2 * time.Second)
	for !(sawAdded && sawPrompt && sawCompleted) {
		select {
		case ev := <-ch:
			switch ev.kind {
			case acpTabAdded:
				if ev.id == "task-one" {
					sawAdded = true
				}
			case acpTabPrompt:
				sawPrompt = true
				gotPromptText = ev.text
			case acpTabStream:
				if ev.ev.State == acpclient.StateCompleted {
					sawCompleted = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out; added=%v prompt=%v completed=%v", sawAdded, sawPrompt, sawCompleted)
		}
	}

	if gotPromptText != "go read it" {
		t.Errorf("prompt text = %q, want %q", gotPromptText, "go read it")
	}
	conn.mu.Lock()
	cwd := conn.connectCWD
	prompts := append([]string(nil), conn.promptsSent...)
	conn.mu.Unlock()
	if cwd != "/work/task-one" {
		t.Errorf("Connect cwd = %q, want the session's first workspace", cwd)
	}
	if len(prompts) != 1 || prompts[0] != "go read it" {
		t.Errorf("prompts sent = %v, want [\"go read it\"]", prompts)
	}
}

func TestWatchEmitsRemovedWhenSessionDirGone(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-gone")

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "")
	defer stopWatch(cancel, ch)

	// Wait for the tab to be added, then delete the session directory.
	waitForKind(t, ch, acpTabAdded, 2*time.Second)
	if err := store.Remove("task-gone"); err != nil {
		t.Fatalf("remove session: %v", err)
	}

	ev := waitForKind(t, ch, acpTabRemoved, 2*time.Second)
	if ev.id != "task-gone" {
		t.Errorf("removed id = %q, want task-gone", ev.id)
	}
}

func TestWatchDialFailureMarksDisconnected(t *testing.T) {
	root := t.TempDir()
	writeRunningSession(t, root, "task-stale")

	dial := func(_ context.Context, _ string) (acpConn, error) {
		return nil, context.DeadlineExceeded // any dial error
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "")
	defer stopWatch(cancel, ch)

	waitForKind(t, ch, acpTabAdded, 2*time.Second)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.kind == acpTabStream && ev.ev.State == acpclient.StateDisconnected {
				return // success: a dead socket surfaces as a disconnected tab
			}
		case <-deadline:
			t.Fatal("dial failure never surfaced a disconnected stream event")
		}
	}
}

// agentMessageFrame is one recorded ACP stream-log line carrying an assistant
// text chunk — what replayPriorContext decodes back into a streamed Event.
func agentMessageFrame(text string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}` + "\n"
}

// TestWatchReconnectReplaysAndSkipsPrompt models the reconnect-on-restart path: a
// session already prompted in a prior TUI run (PromptCount>0) with recorded
// output. The watcher must replay the prior prompt + output and must NOT re-send
// the opening prompt over the wire (which would restart the agent).
func TestWatchReconnectReplaysAndSkipsPrompt(t *testing.T) {
	root := t.TempDir()
	store := session.Store{Root: root}

	logPath := filepath.Join(store.Dir("task-resume"), "stream.log")
	if err := os.MkdirAll(store.Dir("task-resume"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(agentMessageFrame("prior output")), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := session.Session{
		ID:          "task-resume",
		SandboxName: "task-resume",
		Status:      session.StatusRunning,
		CreatedAt:   time.Now(),
		SocketPath:  store.SocketPath("task-resume"),
		Workspaces:  []string{"/work/task-resume"},
		LogPath:     logPath,
		PromptCount: 1,
	}
	if err := store.Write(rec); err != nil {
		t.Fatalf("write session: %v", err)
	}

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)

	var (
		sawPrompt, sawReplay, sawConnected bool
		promptText, replayText             string
	)
	deadline := time.After(2 * time.Second)
	for !(sawPrompt && sawReplay && sawConnected) {
		select {
		case ev := <-ch:
			switch ev.kind {
			case acpTabPrompt:
				sawPrompt = true
				promptText = ev.text
			case acpTabStream:
				switch ev.ev.State {
				case acpclient.StateStreaming:
					if ev.ev.Text != "" {
						sawReplay = true
						replayText = ev.ev.Text
					}
				case acpclient.StateConnected:
					sawConnected = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out; prompt=%v replay=%v connected=%v", sawPrompt, sawReplay, sawConnected)
		}
	}

	if promptText != "go read it" {
		t.Errorf("replayed prompt = %q, want %q", promptText, "go read it")
	}
	if replayText != "prior output" {
		t.Errorf("replayed output = %q, want %q", replayText, "prior output")
	}
	conn.mu.Lock()
	prompts := append([]string(nil), conn.promptsSent...)
	conn.mu.Unlock()
	if len(prompts) != 0 {
		t.Errorf("reconnect re-sent the opening prompt over the wire: %v", prompts)
	}
}

// TestWatchDialFailureCleansUpDeadSession asserts a session whose socket won't
// dial (sandbox gone) is routed to cleanup: its leftover directory is removed and
// the tab is dropped via acpTabRemoved.
func TestWatchDialFailureCleansUpDeadSession(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-dead")

	dial := func(_ context.Context, _ string) (acpConn, error) {
		return nil, context.DeadlineExceeded // any dial error: nothing is listening
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "")
	defer stopWatch(cancel, ch)

	ev := waitForKind(t, ch, acpTabRemoved, 2*time.Second)
	if ev.id != "task-dead" {
		t.Errorf("removed id = %q, want task-dead", ev.id)
	}
	// The orphaned directory must be reclaimed.
	waitForDirGone(t, store.Dir("task-dead"), 2*time.Second)
}

// waitForDirGone polls until dir no longer exists or the timeout elapses.
func waitForDirGone(t *testing.T, dir string, dur time.Duration) {
	t.Helper()
	deadline := time.After(dur)
	for {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return // cleaned up
		}
		select {
		case <-deadline:
			t.Fatalf("directory %s was not removed", dir)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestWatchSandboxGoneCleansUpStaleSession asserts that when a discovered
// session's backing sandbox is gone (the probe reports it absent), the watcher
// reaps the stale directory and drops the tab WITHOUT ever dialing the leftover
// socket — the socket can't be trusted once the sandbox is gone, and dialing a
// lingering one could hang with no per-dial timeout.
func TestWatchSandboxGoneCleansUpStaleSession(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-orphan")

	var dialed int32
	dial := func(_ context.Context, _ string) (acpConn, error) {
		atomic.AddInt32(&dialed, 1)
		return newFakeACPConn(), nil // would "succeed" — but must never be called
	}
	goneProbe := func(_ context.Context, _ string) (bool, error) { return false, nil }

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, goneProbe, "go read it")
	defer stopWatch(cancel, ch)

	// The stale tab is marked dead and dropped.
	var sawDisconnected bool
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-ch:
			switch {
			case ev.kind == acpTabStream && ev.ev.State == acpclient.StateDisconnected:
				sawDisconnected = true
			case ev.kind == acpTabRemoved && ev.id == "task-orphan":
				if !sawDisconnected {
					t.Error("tab removed without first marking it disconnected")
				}
				if n := atomic.LoadInt32(&dialed); n != 0 {
					t.Errorf("dialed a stale socket whose sandbox is gone (%d times)", n)
				}
				// The orphaned directory must be reclaimed.
				waitForDirGone(t, store.Dir("task-orphan"), 2*time.Second)
				return
			}
		case <-deadline:
			t.Fatal("sandbox-gone session was never cleaned up")
		}
	}
}

// TestWatchSandboxProbeErrorFallsThroughToConnection asserts an inconclusive
// probe (sbx unavailable) does NOT reap the session: the watcher falls through
// to dialing and lets the connection's own behavior decide liveness, so a flaky
// `sbx ls` can never tear down a session whose socket is actually live.
func TestWatchSandboxProbeErrorFallsThroughToConnection(t *testing.T) {
	root := t.TempDir()
	writeRunningSession(t, root, "task-probeerr")

	conn := newFakeACPConn()
	var dialed int32
	dial := func(_ context.Context, _ string) (acpConn, error) {
		atomic.AddInt32(&dialed, 1)
		return conn, nil
	}
	errProbe := func(_ context.Context, _ string) (bool, error) {
		return false, context.DeadlineExceeded // inconclusive: probe couldn't run
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, errProbe, "go read it")
	defer stopWatch(cancel, ch)

	// A live session connects and streams despite the probe error.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.kind == acpTabStream && ev.ev.State == acpclient.StateConnected {
				if n := atomic.LoadInt32(&dialed); n == 0 {
					t.Error("probe error short-circuited the dial instead of falling through")
				}
				return
			}
			if ev.kind == acpTabRemoved {
				t.Fatal("inconclusive probe wrongly reaped a live session")
			}
		case <-deadline:
			t.Fatal("session never connected after an inconclusive probe")
		}
	}
}

// TestWatchNewSessionMarksPrompted asserts that after the watcher drives a fresh
// session's opening prompt it records PromptCount in session.json, so a later
// restart reconnects-and-replays instead of re-prompting.
func TestWatchNewSessionMarksPrompted(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-fresh")

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "go read it")
	go func() {
		for range ch { // drain so the watcher never blocks emitting
		}
	}()

	deadline := time.After(2 * time.Second)
	for {
		rec, err := store.Read("task-fresh")
		if err == nil && rec.PromptCount == 1 {
			return // marked
		}
		select {
		case <-deadline:
			t.Fatalf("PromptCount never reached 1 (err=%v, count=%d)", err, rec.PromptCount)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestWatchHandshakeTimeoutReapsWedgedSession is the regression guard for the
// "daemon thinks the task is running but it is hung" failure. The session's
// socket accepts a connection (the wrapper is up and the sandbox is alive, so
// the probe passes and the dial succeeds), but the agent never answers the ACP
// handshake. Without a bound, conn.Connect blocks on the unbounded session
// context forever. With acpHandshakeTimeout the watcher must give up, reap the
// session, and return rather than strand.
func TestWatchHandshakeTimeoutReapsWedgedSession(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-wedged")
	rec, err := store.Read("task-wedged")
	if err != nil {
		t.Fatalf("read session: %v", err)
	}

	conn := newFakeACPConn()
	conn.connectBlocks = true // accepts the connection but never answers initialize
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	// Buffered so the watcher's tab-added/removed emits never block this test,
	// which deliberately does not run a concurrent drainer.
	out := make(chan acpTabEvent, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchOneACPSession(context.Background(), out, dial, aliveProbe, store, rec, "go read it", 20*time.Millisecond, time.Minute)
	}()

	select {
	case <-done:
		// Returned — the handshake bound fired instead of hanging.
	case <-time.After(2 * time.Second):
		t.Fatal("watchOneACPSession hung past the handshake timeout against a wedged agent")
	}

	// A timed-out handshake is a dead session: its directory must be reclaimed.
	waitForDirGone(t, store.Dir("task-wedged"), 2*time.Second)
}

// TestWatchTurnIdleTimeoutEndsSilentTurn is the regression guard for the
// stalled-after-success failure: the agent starts its turn but then goes
// permanently silent without ending it (work done, task file may already say
// success, but conn.Prompt never returns). The idle-turn watchdog must abort the
// turn after acpTurnIdleTimeout of no frames so the watcher returns, the wrapper
// unwinds, and the daemon advances to the commit step instead of stalling.
func TestWatchTurnIdleTimeoutEndsSilentTurn(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-silent")
	rec, err := store.Read("task-silent")
	if err != nil {
		t.Fatalf("read session: %v", err)
	}

	conn := newFakeACPConn()
	conn.promptBlocks = true // turn starts but never streams another frame or ends
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }

	out := make(chan acpTabEvent, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Generous handshake bound, tiny idle bound: only the turn watchdog should fire.
		watchOneACPSession(context.Background(), out, dial, aliveProbe, store, rec, "go read it", time.Minute, 30*time.Millisecond)
	}()

	select {
	case <-done:
		// Returned — the idle watchdog aborted the silent turn instead of hanging.
	case <-time.After(2 * time.Second):
		t.Fatal("watchOneACPSession hung on a silent, never-ending turn")
	}

	if n := conn.numPrompts(); n != 1 {
		t.Errorf("the turn should have been started (1 prompt) before the watchdog fired, got %d", n)
	}
}

// TestWatchRecycledSessionIDStartsFreshWatcher is the regression guard for the
// retry-hang root cause: orch reuses a per-task session id across task-agent
// retries, removing the prior session directory and recreating one under the
// SAME id — often within a single poll interval, so the "directory gone" reap
// never observes the gap. The stale active-map entry from the prior (returned)
// watcher must NOT suppress the new instance; the watcher distinguishes them by
// CreatedAt and starts a fresh watcher that connects and prompts the new
// session. Without the fix the recycled session is never watched, never
// prompted, and hangs with an empty stream log.
func TestWatchRecycledSessionIDStartsFreshWatcher(t *testing.T) {
	root := t.TempDir()
	store := writeRunningSession(t, root, "task-recycled")

	var mu sync.Mutex
	var conns []*fakeACPConn
	dial := func(_ context.Context, _ string) (acpConn, error) {
		c := newFakeACPConn()
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)
	go func() {
		for range ch { // drain so the watcher never blocks emitting
		}
	}()

	// First instance: dialed and prompted.
	waitForCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(conns) >= 1 && conns[0].numPrompts() == 1
	}, "first session was never dialed and prompted")

	// Simulate a task-agent retry: the SAME id reappears with a new CreatedAt,
	// its directory never having been observed missing (PromptCount reset, as a
	// fresh wrapper writes a brand-new record).
	rec, err := store.Read("task-recycled")
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	rec.CreatedAt = rec.CreatedAt.Add(time.Hour)
	rec.PromptCount = 0
	if err := store.Write(rec); err != nil {
		t.Fatalf("rewrite session: %v", err)
	}

	// The recycled id must get a FRESH watcher that connects and prompts the new
	// instance, rather than being skipped because of the stale active entry.
	waitForCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(conns) >= 2 && conns[1].numPrompts() == 1
	}, "recycled session id was skipped — no fresh watcher dialed/prompted it")
}

// TestWatchStartingSessionGetsPlaceholderThenTransitionsToRunning models a
// session discovered mid-boot (session.StatusStarting, no socket to dial yet —
// e.g. a cold sandbox still bringing up dockerd + the agent). It must surface
// as a placeholder tab immediately, without ever being dialed, and once the
// wrapper flips it to StatusRunning the watcher must dial and prompt it like
// any other freshly-running session — the SAME tab carrying through rather
// than a remove+re-add.
func TestWatchStartingSessionGetsPlaceholderThenTransitionsToRunning(t *testing.T) {
	root := t.TempDir()
	store := session.Store{Root: root}
	createdAt := time.Now()
	rec := session.Session{
		ID:          "task-cold-boot",
		SandboxName: "task-cold-boot",
		Status:      session.StatusStarting,
		CreatedAt:   createdAt,
		SocketPath:  store.SocketPath("task-cold-boot"),
		Workspaces:  []string{"/work/task-cold-boot"},
	}
	if err := store.Write(rec); err != nil {
		t.Fatalf("write session: %v", err)
	}

	var dialed, sawPlaceholder atomic.Bool
	var placeholderID atomic.Value
	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) {
		dialed.Store(true)
		return conn, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)
	// Drain continuously: watchOneACPSession's first act is emitACP(acpTabAdded)
	// on the unbuffered channel, so the dial that follows can never happen
	// unless every event (this one included) keeps being read off ch.
	go func() {
		for ev := range ch {
			if ev.kind == acpTabStarting {
				sawPlaceholder.Store(true)
				placeholderID.Store(ev.id)
			}
		}
	}()

	// The placeholder tab must appear right away, while the session is still
	// starting, and nothing should dial it.
	waitForCond(t, 2*time.Second, sawPlaceholder.Load, "placeholder tab for the starting session never appeared")
	if id, _ := placeholderID.Load().(string); id != "task-cold-boot" {
		t.Errorf("placeholder id = %q, want task-cold-boot", id)
	}
	time.Sleep(30 * time.Millisecond) // several poll intervals
	if dialed.Load() {
		t.Fatal("a still-starting session must not be dialed")
	}

	// Flip the session to running, as the wrapper does once the ACP client is
	// confirmed up.
	rec.Status = session.StatusRunning
	if err := store.Write(rec); err != nil {
		t.Fatalf("rewrite session as running: %v", err)
	}

	// The same id must now be dialed and prompted — the transition promotes the
	// existing tab rather than requiring a fresh acpTabAdded.
	waitForCond(t, 2*time.Second, func() bool {
		return dialed.Load() && conn.numPrompts() == 1
	}, "session never transitioned from starting placeholder to a dialed, prompted watch")
}

// writeStartingSession persists a StatusStarting session.json under root,
// with the given CreatedAt, so the watcher discovers it as a placeholder.
func writeStartingSession(t *testing.T, root, id string, createdAt time.Time) session.Store {
	t.Helper()
	store := session.Store{Root: root}
	rec := session.Session{
		ID:          id,
		SandboxName: id,
		Status:      session.StatusStarting,
		CreatedAt:   createdAt,
		SocketPath:  store.SocketPath(id),
		Workspaces:  []string{"/work/" + id},
	}
	if err := store.Write(rec); err != nil {
		t.Fatalf("write session %s: %v", id, err)
	}
	return store
}

// TestWatchStartingSessionReapedWhenSandboxGoneAfterGrace asserts that a
// StatusStarting session whose CreatedAt is already past acpStartingGracePeriod
// and whose sandbox probe reports gone gets reaped: the placeholder is dropped
// (acpTabRemoved) and its on-disk directory is removed. This is the "wrapper
// crashed before ever creating the sandbox" case the task exists to fix.
func TestWatchStartingSessionReapedWhenSandboxGoneAfterGrace(t *testing.T) {
	root := t.TempDir()
	store := writeStartingSession(t, root, "task-orphan-starting", time.Now().Add(-acpStartingGracePeriod-time.Second))

	goneProbe := func(_ context.Context, _ string) (bool, error) { return false, nil }
	var dialed atomic.Bool
	dial := func(_ context.Context, _ string) (acpConn, error) {
		dialed.Store(true)
		return newFakeACPConn(), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, goneProbe, "go read it")
	defer stopWatch(cancel, ch)

	ev := waitForKind(t, ch, acpTabRemoved, 2*time.Second)
	if ev.id != "task-orphan-starting" {
		t.Errorf("removed id = %q, want task-orphan-starting", ev.id)
	}
	waitForDirGone(t, store.Dir("task-orphan-starting"), 2*time.Second)
	if dialed.Load() {
		t.Error("a starting session must never be dialed")
	}
}

// TestWatchStartingSessionNotReapedWithinGrace asserts a freshly-starting
// session (CreatedAt just now) is NOT reaped even though its sandbox probe
// reports gone — the brief window between store.Write(StatusStarting, ...)
// and the wrapper's sbx create is a legitimate race, not staleness.
func TestWatchStartingSessionNotReapedWithinGrace(t *testing.T) {
	root := t.TempDir()
	writeStartingSession(t, root, "task-fresh-starting", time.Now())

	goneProbe := func(_ context.Context, _ string) (bool, error) { return false, nil }
	var dialed atomic.Bool
	dial := func(_ context.Context, _ string) (acpConn, error) {
		dialed.Store(true)
		return newFakeACPConn(), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, goneProbe, "go read it")
	defer stopWatch(cancel, ch)

	waitForKind(t, ch, acpTabStarting, 2*time.Second)

	// Give the watcher several poll intervals to (wrongly) reap it.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			if ev.kind == acpTabRemoved {
				t.Fatalf("starting session reaped within its grace period: %+v", ev)
			}
		case <-deadline:
			if dialed.Load() {
				t.Error("a starting session must never be dialed")
			}
			return
		}
	}
}

// TestWatchStartingSessionNotReapedWhenProbeErrors asserts that a starting
// session past its grace period is NOT reaped when the sandbox probe is
// inconclusive (errors) — the same conservative rule applied to running
// sessions applies here too.
func TestWatchStartingSessionNotReapedWhenProbeErrors(t *testing.T) {
	root := t.TempDir()
	writeStartingSession(t, root, "task-starting-probeerr", time.Now().Add(-acpStartingGracePeriod-time.Second))

	errProbe := func(_ context.Context, _ string) (bool, error) {
		return false, context.DeadlineExceeded
	}
	var dialed atomic.Bool
	dial := func(_ context.Context, _ string) (acpConn, error) {
		dialed.Store(true)
		return newFakeACPConn(), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, errProbe, "go read it")
	defer stopWatch(cancel, ch)

	waitForKind(t, ch, acpTabStarting, 2*time.Second)

	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			if ev.kind == acpTabRemoved {
				t.Fatalf("inconclusive probe wrongly reaped a starting session: %+v", ev)
			}
		case <-deadline:
			if dialed.Load() {
				t.Error("a starting session must never be dialed")
			}
			return
		}
	}
}

// TestWatchStartingSessionNotReapedWhenSandboxAlive asserts that a starting
// session past its grace period whose sandbox the probe confirms alive is NOT
// reaped — a slow-but-legitimate boot must survive as long as the sandbox
// genuinely exists.
func TestWatchStartingSessionNotReapedWhenSandboxAlive(t *testing.T) {
	root := t.TempDir()
	writeStartingSession(t, root, "task-starting-alive", time.Now().Add(-acpStartingGracePeriod-time.Second))

	var dialed atomic.Bool
	dial := func(_ context.Context, _ string) (acpConn, error) {
		dialed.Store(true)
		return newFakeACPConn(), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)

	waitForKind(t, ch, acpTabStarting, 2*time.Second)

	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			if ev.kind == acpTabRemoved {
				t.Fatalf("a starting session with a confirmed-alive sandbox was reaped: %+v", ev)
			}
		case <-deadline:
			if dialed.Load() {
				t.Error("a starting session must never be dialed")
			}
			return
		}
	}
}

// waitForCond polls cond until it returns true or the deadline elapses, failing
// the test with msg on timeout.
func waitForCond(t *testing.T, dur time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.After(dur)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			t.Fatal(msg)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// stopWatch shuts the watcher down deterministically: it cancels the context and
// then drains the event channel until it closes. watchACPSessions closes the
// channel only after wg.Wait() returns — i.e. after every per-session goroutine
// has finished, including any trailing markPrompted store.Write. Waiting for that
// close before the test returns keeps those late writes from racing t.TempDir's
// RemoveAll cleanup (which otherwise fails with "directory not empty").
func stopWatch(cancel context.CancelFunc, ch <-chan acpTabEvent) {
	cancel()
	for range ch {
	}
}

// waitForKind drains ch until an event of the given kind arrives or the timeout
// elapses.
func waitForKind(t *testing.T, ch <-chan acpTabEvent, kind acpEventKind, dur time.Duration) acpTabEvent {
	t.Helper()
	deadline := time.After(dur)
	for {
		select {
		case ev := <-ch:
			if ev.kind == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event kind %d", kind)
			return acpTabEvent{}
		}
	}
}

// writePersistentSession persists a running, persistent (wolf) session.json.
func writePersistentSession(t *testing.T, root, id string, promptCount int) session.Store {
	t.Helper()
	store := session.Store{Root: root}
	if err := store.Write(session.Session{
		ID:          id,
		SandboxName: id,
		Status:      session.StatusRunning,
		CreatedAt:   time.Now(),
		SocketPath:  store.SocketPath(id),
		Workspaces:  []string{"/work/" + id},
		Kind:        "wolf",
		Persistent:  true,
		PromptCount: promptCount,
	}); err != nil {
		t.Fatalf("write session %s: %v", id, err)
	}
	return store
}

// TestWatchPersistentSessionStaysConnectedAndRelaysTypedMessages is the wolf's
// TUI contract: the opening prompt is driven once, but — unlike a one-shot agent
// — the watcher does NOT disconnect when that turn ends; it keeps the
// connection, and whatever the human types (acpInputs.Send) goes out as the next
// turn and is echoed into the tab.
func TestWatchPersistentSessionStaysConnectedAndRelaysTypedMessages(t *testing.T) {
	root := t.TempDir()
	writePersistentSession(t, root, "wolf-one", 0)

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }
	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "open")
	defer stopWatch(cancel, ch)

	// Collect everything the watcher emits (it blocks on an unread channel).
	var (
		evMu   sync.Mutex
		events []acpTabEvent
	)
	go func() {
		for ev := range ch {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		}
	}()
	sawEvent := func(match func(acpTabEvent) bool) bool {
		evMu.Lock()
		defer evMu.Unlock()
		for _, ev := range events {
			if match(ev) {
				return true
			}
		}
		return false
	}
	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	waitUntil("an interactive tab", func() bool {
		return sawEvent(func(ev acpTabEvent) bool { return ev.kind == acpTabAdded && ev.id == "wolf-one" && ev.interactive })
	})
	waitUntil("the opening prompt", func() bool { return conn.numPrompts() == 1 })

	// The opening turn is over; the connection must stay open (a one-shot watcher
	// closes it here).
	time.Sleep(100 * time.Millisecond)
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	if closed {
		t.Fatal("watcher closed a persistent session's connection after its first turn")
	}

	// Typing into the tab reaches the agent as the next turn.
	waitUntil("input registration", func() bool { return acpInputs.Send("wolf-one", "what failed?") == nil })
	waitUntil("the typed message to be sent", func() bool { return conn.numPrompts() == 2 })
	conn.mu.Lock()
	sent := append([]string(nil), conn.promptsSent...)
	conn.mu.Unlock()
	if sent[0] != "open" || sent[1] != "what failed?" {
		t.Fatalf("prompts sent = %v, want [open, what failed?]", sent)
	}
	// The typed message is echoed into the tab as a prompt block.
	waitUntil("the typed message echo", func() bool {
		return sawEvent(func(ev acpTabEvent) bool { return ev.kind == acpTabPrompt && ev.text == "what failed?" })
	})
}

// A reconnected persistent session (PromptCount>0) must not be re-prompted but
// must still accept typed messages.
func TestWatchPersistentReconnectAcceptsInputWithoutReprompting(t *testing.T) {
	root := t.TempDir()
	writePersistentSession(t, root, "wolf-re", 1)

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }
	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "open")
	defer stopWatch(cancel, ch)
	go func() {
		for range ch {
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := acpInputs.Send("wolf-re", "still there?"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reconnected persistent session never registered for input")
		}
		time.Sleep(5 * time.Millisecond)
	}
	deadline = time.Now().Add(2 * time.Second)
	for conn.numPrompts() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	conn.mu.Lock()
	sent := append([]string(nil), conn.promptsSent...)
	conn.mu.Unlock()
	if len(sent) != 1 || sent[0] != "still there?" {
		t.Fatalf("prompts sent = %v, want only the typed message (no opening re-prompt)", sent)
	}
}

// TestWatchOneShotSessionRejectsInput: only persistent sessions take typed
// input, and a one-shot session still disconnects after its turn.
func TestWatchOneShotSessionRejectsInput(t *testing.T) {
	root := t.TempDir()
	writeRunningSession(t, root, "task-shot")

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }
	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "go")
	defer stopWatch(cancel, ch)

	added := waitForKind(t, ch, acpTabAdded, 2*time.Second)
	if added.interactive {
		t.Error("a one-shot session's tab must not be interactive")
	}
	if err := acpInputs.Send("task-shot", "hello?"); err == nil {
		t.Error("Send to a one-shot session should fail")
	}
}

func TestACPInputRouter(t *testing.T) {
	r := &acpInputRouter{pendingInput: map[string]chan string{}}
	if err := r.Send("nobody", "x"); err == nil {
		t.Error("Send to an unregistered session should fail")
	}
	ch := r.register("s")
	for i := 0; i < acpInputQueue; i++ {
		if err := r.Send("s", "m"); err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
	}
	if err := r.Send("s", "overflow"); err == nil {
		t.Error("Send past the queue bound should fail rather than block")
	}
	// A recycled id's new queue must survive the old watcher's late unregister.
	newCh := r.register("s")
	r.unregister("s", ch)
	if err := r.Send("s", "x"); err != nil {
		t.Errorf("stale unregister removed the replacement queue: %v", err)
	}
	r.unregister("s", newCh)
	if err := r.Send("s", "x"); err == nil {
		t.Error("Send after unregister should fail")
	}
}

// When a persistent session's connection closes (the wrapper ended the
// conversation: project unblocked, idle, agent exit), its watcher must stop
// accepting input rather than queue messages nobody will send.
func TestWatchPersistentStopsWhenConnectionCloses(t *testing.T) {
	root := t.TempDir()
	writePersistentSession(t, root, "wolf-end", 1)

	conn := newFakeACPConn()
	dial := func(_ context.Context, _ string) (acpConn, error) { return conn, nil }
	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 10*time.Millisecond, dial, aliveProbe, "open")
	defer stopWatch(cancel, ch)
	go func() {
		for range ch {
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for acpInputs.Send("wolf-end", "ping") != nil {
		if time.Now().After(deadline) {
			t.Fatal("session never registered for input")
		}
		time.Sleep(5 * time.Millisecond)
	}
	conn.Close() // the wrapper went away

	deadline = time.Now().Add(2 * time.Second)
	for acpInputs.Send("wolf-end", "ping") == nil {
		if time.Now().After(deadline) {
			t.Fatal("watcher still accepting input after its connection closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWatchFailedSessionShowsError: a session the wrapper marked failed before
// its agent ran (a preflight, sandbox create) gets an acpTabFailed carrying
// the recorded error — not a placeholder that reads as still starting — and
// is never dialed.
func TestWatchFailedSessionShowsError(t *testing.T) {
	root := t.TempDir()
	store := session.Store{Root: root}
	if err := store.Write(session.Session{
		ID:          "commit-first",
		SandboxName: "commit-first",
		Status:      session.StatusFailed,
		CreatedAt:   time.Now(),
		SocketPath:  store.SocketPath("commit-first"),
		Error:       "git TLS preflight FAILED: SSL certificate problem",
	}); err != nil {
		t.Fatal(err)
	}
	dial := func(_ context.Context, _ string) (acpConn, error) {
		t.Error("a failed session must never be dialed")
		return newFakeACPConn(), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := watchACPSessions(ctx, root, 5*time.Millisecond, dial, aliveProbe, "go read it")
	defer stopWatch(cancel, ch)

	ev := waitForKind(t, ch, acpTabFailed, 2*time.Second)
	if ev.id != "commit-first" || !strings.Contains(ev.text, "SSL certificate problem") {
		t.Errorf("acpTabFailed = %+v, want id commit-first with the recorded error", ev)
	}

	var tabs acpTabs
	tabs.markFailed(ev.id, ev.title, ev.text)
	tab, _ := tabs.selected()
	if tab.status != acpclient.StateErrored || tab.placeholder {
		t.Errorf("tab status = %v placeholder = %v, want errored, not a placeholder", tab.status, tab.placeholder)
	}
	if body := renderACPTabBody(tab, 80, 20, false); !strings.Contains(body, "failed to start") || !strings.Contains(body, "SSL certificate problem") {
		t.Errorf("tab body missing failure: %q", body)
	}
}
