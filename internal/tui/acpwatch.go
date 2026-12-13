package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
)

// acpwatch.go is the live wiring behind the ACP tab view: it discovers sessions
// by polling the on-disk session.Store, dials each one's agent.sock over ACP,
// drives the opening prompt, and streams the lifecycle/output events back to the
// TUI as acpTabEvents. The pure tab state in acptabs.go consumes those events;
// keeping discovery + transport here means the model never touches a socket.

// acpEventKind tags an acpTabEvent so the model knows which mutation to apply.
type acpEventKind int

const (
	// acpTabAdded creates a tab — a session just appeared and is being watched.
	acpTabAdded acpEventKind = iota
	// acpTabStarting creates a placeholder tab for a session discovered in
	// session.StatusStarting — no watcher is dialing it yet (there is nothing to
	// dial: the wrapper hasn't confirmed the ACP client is up), but the session
	// exists and should already be visible in the tab bar.
	acpTabStarting
	// acpTabPrompt records a prompt the TUI sent to the session.
	acpTabPrompt
	// acpTabStream carries one acpclient.Event (lifecycle transition or streamed
	// assistant chunk) for a session.
	acpTabStream
	// acpTabRemoved drops a tab — the session's directory is gone (cleaned up).
	acpTabRemoved
	// acpTabFailed marks a session's tab as failed before its agent ever ran
	// (session.StatusFailed — sandbox create or push preflight failed); text is
	// the wrapper's recorded error. Creates the tab if it doesn't exist yet.
	acpTabFailed
)

// acpTabEvent is one mutation to the tab view, delivered over the watcher's
// channel and handled in model.Update. Only the fields relevant to kind are set.
type acpTabEvent struct {
	kind  acpEventKind
	id    string
	title string
	text  string          // acpTabPrompt: the prompt text; acpTabFailed: the error
	ev    acpclient.Event // acpTabStream: the lifecycle/stream event
	// interactive (acpTabAdded): the session is persistent/conversational, so
	// the tab accepts typed messages (see acpInputs).
	interactive bool
}

// acpConn is the subset of *acpclient.Client the watcher drives. It is an
// interface so tests can substitute an in-memory fake without a real socket.
type acpConn interface {
	Connect(ctx context.Context, cwd string) error
	Adopt(sessionID string) error
	Prompt(ctx context.Context, text string) (stopReason string, err error)
	Events() <-chan acpclient.Event
	Close() error
}

// acpDialer opens a connection to a session's agent.sock. Production uses
// realDialer (acpclient.Dial); tests inject a fake.
type acpDialer func(ctx context.Context, socketPath string) (acpConn, error)

// sandboxProbe reports whether the named sbx sandbox still exists. It is how the
// watcher verifies a discovered session's backing sandbox is alive before
// trusting its socket: a crashed wrapper can leave an agent.sock behind that
// still accepts a connection (or hangs without ever answering) even though
// nothing is bridging it to a live agent, and there is no per-dial timeout to
// rescue a watcher that blocks on such a socket. A definitive "gone" lets the
// watcher reap the stale session without dialing at all.
//
// The boolean is only meaningful when err is nil: alive=false with a nil error
// means the sandbox is authoritatively absent. A non-nil error means the probe
// itself could not run (sbx missing, transient failure) and is inconclusive —
// the caller must NOT treat the session as dead on that basis and falls back to
// letting the connection's own behavior decide.
type sandboxProbe func(ctx context.Context, sandboxName string) (alive bool, err error)

// SandboxProber is implemented by an InteractiveLauncher that can answer
// sandbox liveness from the daemon's cached `sbx ls` (Daemon.SandboxAlive).
// Run's ACP watcher then probes through it instead of running `sbx ls`
// itself, so the TUI and the daemon share one list.
type SandboxProber interface {
	SandboxAlive(ctx context.Context, sandboxName string) (bool, error)
}

// realDialer is the production dialer. It wraps acpclient.DialWith so a dial
// failure yields a genuinely nil interface (returning a typed-nil *Client would
// make the interface non-nil and defeat the caller's err check).
//
// ObserveResponses surfaces other clients' responses as EventResponse. The
// watcher needs them to see the end of a turn the daemon started (its
// session/prompt response carries the stopReason); see watchOneACPSession.
func realDialer(ctx context.Context, socketPath string) (acpConn, error) {
	c, err := acpclient.DialWith(ctx, socketPath, acpclient.Options{ObserveResponses: true})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// defaultACPPrompt is the opening turn the TUI sends to a freshly-connected ACP
// session, unless the daemon claimed it first (the daemon sends the same text;
// see watchOneACPSession) — the same instruction the host terminal-tab path
// bakes into claude's argv.
// The sandboxed agent reads .orch/instructions.md + context.yaml from its mounted
// workspace and proceeds. Recording it as a prompt entry is what makes the tab's
// "prompts sent" half real.
const defaultACPPrompt = "Read .orch/instructions.md and .orch/context.yaml, then follow the instructions."

// acpHandshakeTimeout bounds the ACP handshake (initialize + session/new +
// set_mode) the watcher runs right after dialing a session's socket. A healthy
// claude-acp-client answers these in well under a second. A wedged one inside
// an otherwise-live sandbox — e.g. a reused per-task sandbox whose agent never
// came up after a prior attempt — answers nothing, and acpclient.call blocks on
// the watcher's unbounded session context forever (the sandboxProbe doesn't
// help here: the sandbox itself is alive, only the agent inside it is stuck).
// That is the "daemon thinks the task is running but it is hung" failure — the
// session never ends, so the daemon never retries or blocks. Capping the
// handshake turns that infinite hang into a bounded, recoverable failure. The
// value is deliberately generous so a legitimately cold-starting sandbox (its
// inner dockerd + claude bootstrap on a reused, stopped sandbox) is never
// mistaken for a wedge. The turn itself (Prompt) is NOT bounded here — turns
// can legitimately run for many minutes.
const acpHandshakeTimeout = 2 * time.Minute

// acpStartingGracePeriod bounds how long a session may sit in
// session.StatusStarting before the watcher probes its sandbox and reaps it
// as stale. It reuses acpHandshakeTimeout's value rather than a shorter one:
// the same cold-sandbox-boot slack that a legitimately slow handshake needs
// (see acpHandshakeTimeout) applies just as much to the earlier window before
// the wrapper even starts the ACP client, so a starting session is never
// mistaken for dead while it is still within a normal boot's timing. Do not
// shrink acpHandshakeTimeout to tighten this — widen this constant
// independently instead if the two ever need to diverge.
const acpStartingGracePeriod = acpHandshakeTimeout

// acpTurnIdleTimeout bounds how long a prompt turn may stream NOTHING before the
// watcher gives up on it. It is an idle bound, not a total-duration cap: a turn
// that keeps emitting frames (assistant text, tool calls and their updates)
// resets the clock and may run arbitrarily long. The failure it guards against
// is a turn that goes permanently silent without ending — the agent finished its
// work (the task file may already read success) or wedged, but conn.Prompt never
// returns, so the wrapper never exits and the daemon stalls before the commit
// step. The value is deliberately generous: a single long-running tool call
// (a big build, a slow test suite) streams no intermediate frames, so the bound
// must exceed the longest such call to avoid cutting off live work.
const acpTurnIdleTimeout = 20 * time.Minute

// acpInputQueue bounds how many typed-but-not-yet-sent messages a session's
// pending-input queue holds. Messages queue while a turn is streaming and are
// sent in order once it ends; a full queue rejects the keystroke with an error
// rather than blocking the UI.
const acpInputQueue = 8

// acpInputRouter carries messages a human types in the TUI to the watcher
// goroutine that owns that session's ACP connection. Only persistent
// (conversational) sessions register a pendingInput queue; one-shot agents
// have none, so sending to them fails. It is the TUI→agent half of "type into
// the wolf": the connection (and its ACP session) belongs to the watcher, so
// typed text must be handed to it rather than written to the socket from the
// UI goroutine.
//
// (The queue is not the post-office inbox, inbox.go: it holds what the human
// typed for an agent, not messages agents sent to the human.)
type acpInputRouter struct {
	mu           sync.Mutex
	pendingInput map[string]chan string
}

// acpInputs is the process-wide router: the watcher registers queues here and
// the model sends through it (model.acpSend). Keys are session ids.
var acpInputs = &acpInputRouter{pendingInput: map[string]chan string{}}

// register creates (replacing any stale one) the pendingInput queue for session id.
func (r *acpInputRouter) register(id string) chan string {
	ch := make(chan string, acpInputQueue)
	r.mu.Lock()
	r.pendingInput[id] = ch
	r.mu.Unlock()
	return ch
}

// unregister drops the pendingInput queue for id, but only if it is still ch — a recycled
// session id's new watcher may already have replaced it.
func (r *acpInputRouter) unregister(id string, ch chan string) {
	r.mu.Lock()
	if r.pendingInput[id] == ch {
		delete(r.pendingInput, id)
	}
	r.mu.Unlock()
}

// Send queues text for session id's watcher. It never blocks.
func (r *acpInputRouter) Send(id, text string) error {
	r.mu.Lock()
	ch := r.pendingInput[id]
	r.mu.Unlock()
	if ch == nil {
		return fmt.Errorf("session %s is not accepting input (not connected, or not a conversational session)", id)
	}
	select {
	case ch <- text:
		return nil
	default:
		return fmt.Errorf("session %s: too many unsent messages queued; wait for the agent to finish its turn", id)
	}
}

// WatchACPSessions starts a background watcher over the session store rooted at
// root and returns a channel of tab mutations for the TUI to consume. The
// channel is closed when ctx is cancelled. interval <= 0 defaults to 500ms.
func WatchACPSessions(ctx context.Context, root string, interval time.Duration) <-chan acpTabEvent {
	return watchACPSessions(ctx, root, interval, realDialer, sbx.Alive, defaultACPPrompt)
}

// activeWatch is one live per-session watcher tracked by watchACPSessions.
// createdAt is the watched session's birth time, used to detect when a per-task
// session id has been recycled by a retry (same id, new CreatedAt) so the stale
// watcher can be replaced rather than letting its lingering map entry suppress
// the new instance.
type activeWatch struct {
	cancel    context.CancelFunc
	createdAt time.Time
}

// watchACPSessions is the testable core of WatchACPSessions, taking the dialer
// and opening prompt as parameters.
//
// It polls the store on interval. A session in StatusRunning that isn't already
// being watched gets a per-session goroutine (watchOneACPSession). A session
// still in StatusStarting gets an immediate placeholder tab (acpTabStarting)
// instead of being skipped — the wrapper can take a while to confirm the ACP
// client is up (cold sandbox boot), and the session should already be visible
// (and reachable via the tab bar's scrolling) before there's anything to dial.
// Once a StatusStarting session has sat past acpStartingGracePeriod with no
// live backing sandbox (startingSessionStale), it is reaped the same way a
// dead StatusRunning session is: the placeholder is dropped and its directory
// removed, so a wrapper that crashed or hung before ever reaching
// StatusRunning doesn't leave a permanent phantom tab. A session that has
// disappeared from the listing — its directory cleaned up — has its watcher
// (or placeholder) cancelled/dropped and an acpTabRemoved emitted so the tab
// goes away.
func watchACPSessions(ctx context.Context, root string, interval time.Duration, dial acpDialer, probe sandboxProbe, prompt string) <-chan acpTabEvent {
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	return watchACPSessionsOn(ctx, root, interval, nil, dial, probe, prompt)
}

// acpStartingRecheck is how often an event-woken watcher (wake set) looks at
// the store again while a session sits in session.StatusStarting, so a stale
// one is reaped after acpStartingGracePeriod even when no event arrives.
const acpStartingRecheck = 15 * time.Second

// watchACPSessionsOn is watchACPSessions' loop. It lists the store once at
// start, then again on every tick of interval when wake is nil, or else on
// every receive from wake (an event backend sends one per session event)
// and, while a session is starting, every acpStartingRecheck.
func watchACPSessionsOn(ctx context.Context, root string, interval time.Duration, wake <-chan struct{}, dial acpDialer, probe sandboxProbe, prompt string) <-chan acpTabEvent {
	out := make(chan acpTabEvent)
	go func() {
		defer close(out)
		store, err := session.NewStore(root)
		if err != nil {
			return
		}

		active := map[string]activeWatch{}
		// starting tracks sessions currently shown as a placeholder tab (see
		// acpTabStarting) so each one is announced only once, not on every poll.
		starting := map[string]bool{}
		// failed tracks sessions shown as failed-to-start (see acpTabFailed),
		// keyed by id with the failed instance's CreatedAt, so each failure is
		// announced once and a relaunch under the same id gets a fresh tab.
		failed := map[string]time.Time{}
		var wg sync.WaitGroup
		defer func() {
			for _, w := range active {
				w.cancel()
			}
			wg.Wait()
		}()

		var tick <-chan time.Time
		if wake == nil {
			t := time.NewTicker(interval)
			defer t.Stop()
			tick = t.C
		}
		for {
			sessions, _ := store.List()
			seen := make(map[string]bool, len(sessions))
			for _, s := range sessions {
				seen[s.ID] = true
				if w, watching := active[s.ID]; watching {
					// Same session instance still being watched: nothing to do.
					// But a per-task session id is RECYCLED across task-agent
					// retries — the prior session's directory is removed and a
					// fresh one recreated under the SAME id, frequently within a
					// single poll interval, so the "directory gone" reap below
					// never observes the gap and never clears the stale entry.
					// Its predecessor's watcher has already returned, so the
					// recycled-id session would be skipped here forever: never
					// connected, never prompted, the agent idling on a prompt
					// that never arrives (an indefinite hang with an empty
					// stream log). Distinguish instances by CreatedAt: a changed
					// birth time means a new session wearing a recycled id, so
					// drop the stale watch and fall through to start a fresh one.
					if w.createdAt.Equal(s.CreatedAt) {
						continue
					}
					w.cancel()
					delete(active, s.ID)
					emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: s.ID})
				}
				if at, ok := failed[s.ID]; ok {
					if at.Equal(s.CreatedAt) {
						continue
					}
					// Relaunched under the same id: drop the failed tab so the new
					// instance starts from a clean placeholder.
					delete(failed, s.ID)
					emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: s.ID})
				}
				if s.Status == session.StatusFailed {
					// The wrapper gave up before the agent ran. Say so on the tab
					// rather than leave a placeholder that reads as still starting.
					delete(starting, s.ID)
					failed[s.ID] = s.CreatedAt
					emitACP(ctx, out, acpTabEvent{kind: acpTabFailed, id: s.ID, title: acpTabTitle(s), text: failureText(s)})
					continue
				}
				if s.Status == session.StatusStarting {
					if !starting[s.ID] {
						starting[s.ID] = true
						emitACP(ctx, out, acpTabEvent{kind: acpTabStarting, id: s.ID, title: acpTabTitle(s)})
					}
					if startingSessionStale(ctx, probe, s) {
						delete(starting, s.ID)
						cleanupDeadSession(ctx, out, store, s.ID)
					}
					continue
				}
				delete(starting, s.ID)
				if s.Status != session.StatusRunning {
					// Already ended without ever running: nothing to watch.
					continue
				}
				wctx, cancel := context.WithCancel(ctx)
				active[s.ID] = activeWatch{cancel: cancel, createdAt: s.CreatedAt}
				wg.Add(1)
				go func(s session.Session) {
					defer wg.Done()
					watchOneACPSession(wctx, out, dial, probe, store, s, prompt, acpHandshakeTimeout, acpTurnIdleTimeout)
				}(s)
			}
			// Reap watchers and placeholders whose session directory is gone.
			for id, w := range active {
				if !seen[id] {
					w.cancel()
					delete(active, id)
					emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
				}
			}
			for id := range starting {
				if !seen[id] {
					delete(starting, id)
					emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
				}
			}
			for id := range failed {
				if !seen[id] {
					delete(failed, id)
					emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
				}
			}

			var recheck <-chan time.Time
			if wake != nil && len(starting) > 0 {
				recheck = time.After(acpStartingRecheck)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick:
			case <-wake:
			case <-recheck:
			}
		}
	}()
	return out
}

// watchOneACPSession watches a single session for its lifetime: it announces the
// tab, replays any prior context, dials the socket, pumps every acpclient.Event
// back as an acpTabStream, completes the ACP handshake, and — for a brand-new
// session only, and only if it wins the claim — sends the opening prompt. It
// then stays connected while the agent streams: a persistent session until ctx
// is cancelled (the session's directory was reaped), a one-shot session until
// its single turn ends.
//
// Reconnect is the crux: when the TUI restarts it rediscovers ongoing sessions
// here. Such a session has already been prompted (PromptCount>0), so we must NOT
// re-send the opening prompt — that would restart the agent and duplicate the
// turn — and we replay its recorded scrollback so the tab comes back with its
// prior prompts/output.
//
// The daemon primes sessions too (internal/daemon/priming.go), so a brand-new
// session is not ours to prompt by default. Both sides claim the opening prompt
// with session.Store.ClaimOpeningPrompt (a compare-and-set of PromptCount from
// 0 to 1) before sending it, and only the winner sends. When the daemon wins,
// the watcher only observes: it shows the prompt block, and for a one-shot
// session it disconnects once the daemon's turn ends, as it would after its
// own. Otherwise the TUI would be the last client holding the session open,
// and the wrapper's exit-when-empty would never fire.
//
// A dead session is distinguished from a live one and routed to cleanup three
// ways, in order:
//
//   - The backing sandbox is authoritatively gone (probe). A discovered session
//     whose sbx sandbox no longer exists is stale regardless of what its socket
//     file looks like — a crashed wrapper can leave an agent.sock that still
//     accepts (or hangs without answering), and there is no per-dial timeout to
//     rescue us from blocking on it. So we check liveness first and, when gone,
//     skip the dial entirely, mark the tab dead, and reap the directory.
//   - Socket missing/refused (dial fails) — a stale socket from a wrapper that
//     crashed while its sandbox may even still be up; either way it can't be
//     bridged, so the directory is reaped.
//   - A sandbox that vanishes mid-handshake so the bridge closes the connection.
//
// The first two emit a synthetic StateDisconnected to mark the tab dead; the
// third needs none — acpclient already emits the terminal event over Events(),
// which the pump forwards.
func watchOneACPSession(ctx context.Context, out chan<- acpTabEvent, dial acpDialer, probe sandboxProbe, store session.Store, s session.Session, prompt string, handshakeTimeout, turnIdleTimeout time.Duration) {
	emitACP(ctx, out, acpTabEvent{kind: acpTabAdded, id: s.ID, title: acpTabTitle(s), interactive: s.Persistent})

	// Verify the backing sandbox still exists before trusting the socket. We only
	// reach here for StatusRunning sessions, whose sandbox provably existed when
	// the wrapper flipped them to running, so a "gone" verdict is a genuine
	// after-the-fact teardown (sandbox removed, wrapper crashed) and not the
	// brief starting-window race where the wrapper writes the record before
	// creating the sandbox. An inconclusive probe (error) is ignored so a flaky
	// `sbx ls` never reaps a live session — the connection paths below still
	// catch a truly dead socket.
	if probe != nil && s.SandboxName != "" {
		if alive, err := probe(ctx, s.SandboxName); err == nil && !alive {
			emitACP(ctx, out, acpTabEvent{
				kind: acpTabStream,
				id:   s.ID,
				ev:   acpclient.Event{State: acpclient.StateDisconnected},
			})
			cleanupDeadSession(ctx, out, store, s.ID)
			return
		}
	}

	conn, err := dial(ctx, s.SocketPath)
	if err != nil {
		// Socket missing or connection refused: the backing sandbox is gone. This
		// is a dead session discovered on (re)start — mark it dead and reclaim the
		// orphaned directory.
		emitACP(ctx, out, acpTabEvent{
			kind: acpTabStream,
			id:   s.ID,
			ev:   acpclient.Event{State: acpclient.StateDisconnected, Err: err},
		})
		cleanupDeadSession(ctx, out, store, s.ID)
		return
	}

	// Pump events to the model. The pump owns the Events() channel; it drains to
	// completion when the connection closes. We wait for it before returning so a
	// late emit can never race the parent's close of out. Every frame also pulses
	// activity (non-blocking) so the idle-turn watchdog below can tell a turn
	// that is still working (frames arriving) from one that has gone silent.
	//
	// Other clients' responses (EventResponse) are not shown. The one that
	// matters is the answer to a session/prompt another client (the daemon)
	// sent: it ends that turn, so it is shown as the turn's StateCompleted and
	// signals turnEnded.
	activity := make(chan struct{}, 1)
	turnEnded := make(chan struct{}, 1)
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		for ev := range conn.Events() {
			select {
			case activity <- struct{}{}:
			default:
			}
			if ev.Kind == acpclient.EventResponse {
				stop, ok := turnStopReason(ev.Result)
				if !ok {
					continue
				}
				ev = acpclient.Event{State: acpclient.StateCompleted, StopReason: stop}
				select {
				case turnEnded <- struct{}{}:
				default:
				}
			}
			emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: s.ID, ev: ev})
		}
	}()
	defer func() {
		conn.Close()
		<-pumpDone
	}()

	// Rebuild the tab's prior context before the live stream so reconnected
	// sessions come back with their history above any new output.
	replayedPrompt := replayPriorContext(ctx, out, s, prompt)

	cwd := ""
	if len(s.Workspaces) > 0 {
		cwd = s.Workspaces[0]
	}
	// Join the conversation the session already has, if any: the daemon (or a
	// previous TUI run) created it, and its stream log records the id. Running
	// session/new instead would start a second, empty conversation beside it,
	// and what a human types into the wolf would reach an agent that never read
	// its instructions. The log is read after the dial, so a session/new that
	// lands in between arrives live and is merely duplicated, never lost.
	acpSession, turnDone := scanStreamLog(s.LogPath)
	if acpSession != "" {
		err = conn.Adopt(acpSession)
	} else {
		// Bound the handshake so a wedged agent that accepts the socket
		// connection but never answers initialize cannot hang the watcher
		// indefinitely (see acpHandshakeTimeout). The turn that follows
		// (conn.Prompt) keeps the unbounded session ctx — only the handshake is
		// capped.
		connectCtx, cancelHandshake := context.WithTimeout(ctx, handshakeTimeout)
		err = conn.Connect(connectCtx, cwd)
		cancelHandshake()
	}
	if err != nil {
		// Either the bridge closed the connection because the sandbox is gone,
		// or the handshake timed out against a wedged agent. Both are dead
		// sessions: clean up so the directory is reaped and the deferred
		// conn.Close() unwinds the wrapper, letting the daemon's session-end
		// path retry or block instead of stranding on a hung session.
		cleanupDeadSession(ctx, out, store, s.ID)
		return // terminal event forwarded by the pump on conn.Close()
	}

	// A persistent (conversational) session — the wolf — is typed into, so accept
	// input from the moment the handshake is done: anything typed during the
	// opening turn queues and goes out in order after it.
	var pendingInput chan string
	if s.Persistent {
		pendingInput = acpInputs.register(s.ID)
		defer acpInputs.unregister(s.ID, pendingInput)
	}

	// Drive the opening prompt only for a brand-new session, and only after
	// claiming it. A reconnected session (PromptCount>0) was prompted in a prior
	// run; we already replayed it and re-sending would restart the agent. A lost
	// claim means the daemon (or another TUI) is sending it right now.
	// The prompt block is shown either way: the winner sends the same text —
	// unless the log already showed it (the winner sent it before we read it).
	if prompt != "" && s.PromptCount == 0 && !replayedPrompt {
		emitACP(ctx, out, acpTabEvent{kind: acpTabPrompt, id: s.ID, text: prompt})
	}
	if prompt != "" && s.PromptCount == 0 && claimOpeningPrompt(store, s.ID) {
		// Claimed before the turn, so a TUI restarted mid-turn reconnects
		// (replays) instead of re-prompting, and the daemon never sends it too.
		_ = promptWithIdleWatchdog(ctx, conn, activity, prompt, turnIdleTimeout)

		if !s.Persistent {
			// Orch's non-interactive agents (planning/task/commit) are single-turn:
			// the turn finishing IS the agent's exit signal. Return — whether the
			// turn ended cleanly or the watchdog aborted it — so the deferred
			// conn.Close() fires, the sandboxed claude-acp-client sees EOF on stdio
			// and exits, acp-wrapper returns, and the daemon's session_ended callback
			// dispatches the next stage (commit-after-task, etc.) or re-evaluates the
			// task file (retry vs. block). The pump forwards the trailing
			// StateDisconnected before pumpDone closes, so the tab still transitions
			// completed → dead.
			return
		}
		// A persistent session's first turn is not its end: the wolf typically
		// finishes it by asking the human a question. Stay connected and relay what
		// the human types; the wrapper ends the session on its own terms (agent
		// exit, project unblocked, idle).
	}

	if s.Persistent {
		servePersistentInput(ctx, out, conn, activity, pumpDone, s.ID, pendingInput, turnIdleTimeout)
		return
	}

	// A one-shot session someone else prompted has one turn, and it is not
	// ours. Stay until it ends, then disconnect like the prompting client does.
	// It may already be over (the log holds its stopReason), as when this
	// watcher dialed just before the daemon left. The log was read after the
	// dial, so a turn ending in between still arrives on turnEnded.
	if turnDone {
		return
	}
	select {
	case <-ctx.Done():
	case <-turnEnded:
	case <-pumpDone:
	}
}

// claimOpeningPrompt takes the right to send a session's opening prompt
// (session.Store.ClaimOpeningPrompt). An error counts as a lost claim: the
// record is gone or unreadable, so it is not a session to prompt.
func claimOpeningPrompt(store session.Store, id string) bool {
	won, err := store.ClaimOpeningPrompt(id)
	return err == nil && won
}

// turnStopReason reports whether a JSON-RPC result is a session/prompt
// response, the end of a turn, and its stopReason.
func turnStopReason(result json.RawMessage) (string, bool) {
	var r struct {
		StopReason string `json:"stopReason"`
	}
	if len(result) == 0 || json.Unmarshal(result, &r) != nil || r.StopReason == "" {
		return "", false
	}
	return r.StopReason, true
}

// promptWithIdleWatchdog runs one prompt turn on conn, bounded by IDLE time
// rather than total time: a healthy turn streams frames (assistant text, tool
// calls/updates) continuously, so it is aborted only after idle elapses with no
// frames at all. That silence is the signature of an agent that finished (or
// wedged) without ending its turn — the task file may already say success, but
// conn.Prompt never returns, so the wrapper never exits and the daemon stalls
// before the commit step. A long-but-active turn keeps pulsing activity and is
// never cut off. The watchdog resets on each frame and cancels the turn's
// context when the gap is exceeded.
func promptWithIdleWatchdog(ctx context.Context, conn acpConn, activity <-chan struct{}, text string, idle time.Duration) error {
	promptCtx, cancelPrompt := context.WithCancel(ctx)
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		timer := time.NewTimer(idle)
		defer timer.Stop()
		for {
			select {
			case <-promptCtx.Done():
				return
			case <-activity:
				if !timer.Stop() {
					<-timer.C
				}
				timer.Reset(idle)
			case <-timer.C:
				cancelPrompt() // turn went silent past the idle bound — abort it
				return
			}
		}
	}()

	_, err := conn.Prompt(promptCtx, text)
	cancelPrompt()
	<-watchdogDone
	return err
}

// servePersistentInput relays messages a human types (via acpInputs) to a
// persistent session as successive prompt turns, until the watcher is cancelled
// (the session's directory is gone), the connection closes (pumpDone: the agent
// or wrapper exited), or a turn fails because the connection dropped. Each typed
// message is echoed into the tab as a prompt block before its turn starts. A
// turn that merely goes idle is aborted but does not end the loop — the
// conversation is still usable.
func servePersistentInput(ctx context.Context, out chan<- acpTabEvent, conn acpConn, activity <-chan struct{}, pumpDone <-chan struct{}, id string, pendingInput <-chan string, idle time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-pumpDone:
			return
		case text := <-pendingInput:
			emitACP(ctx, out, acpTabEvent{kind: acpTabPrompt, id: id, text: text})
			if err := promptWithIdleWatchdog(ctx, conn, activity, text, idle); err != nil && errors.Is(err, acpclient.ErrConnectionClosed) {
				return
			}
		}
	}
}

// replayPriorContext rebuilds a reconnected session's transcript from on-disk
// state so its tab returns with the context it had before the TUI restarted. A
// brand-new session (PromptCount==0, empty log) replays nothing. For a session
// that was already prompted, it replays the recorded ACP stream log: agent
// frames as streamed output events, and the prompts clients sent (recorded by
// the bridge, acpclient.PromptRecordMethod) as prompt blocks — "prior context
// (prompts/streamed output as available)". A log from before prompts were
// recorded holds none; then the opening prompt block is re-emitted from prompt
// instead, ahead of the output. It reports whether the log held a recorded
// prompt, so the caller does not show the opening prompt a second time. A
// missing or unreadable log is not an error: reconnection still works, it just
// lacks scrollback.
func replayPriorContext(ctx context.Context, out chan<- acpTabEvent, s session.Session, prompt string) (replayedPrompt bool) {
	var events []acpTabEvent
	if s.LogPath != "" {
		if f, err := os.Open(s.LogPath); err == nil {
			defer f.Close()
			br := bufio.NewReader(f)
			for {
				line, err := br.ReadBytes('\n')
				if len(line) > 0 {
					if rec, ok := acpclient.ParsePromptRecord(line); ok {
						replayedPrompt = true
						events = append(events, acpTabEvent{kind: acpTabPrompt, id: s.ID, text: recordedPromptText(rec)})
					} else if ev, ok := acpclient.ParseStreamFrame(line); ok {
						events = append(events, acpTabEvent{kind: acpTabStream, id: s.ID, ev: ev})
					}
				}
				if err != nil {
					break
				}
			}
		}
	}
	if !replayedPrompt && s.PromptCount > 0 && prompt != "" {
		emitACP(ctx, out, acpTabEvent{kind: acpTabPrompt, id: s.ID, text: prompt})
	}
	for _, ev := range events {
		emitACP(ctx, out, ev)
	}
	return replayedPrompt
}

// recordedPromptText is how a replayed prompt reads in the tab: its text,
// attributed to its sender when one is recorded, so a message injected into the
// session is told apart from the session's own prompts.
func recordedPromptText(rec acpclient.PromptRecord) string {
	switch {
	case rec.Sender != "":
		return "[from " + rec.Sender + "] " + rec.Text
	case rec.Injected:
		return "[injected] " + rec.Text
	}
	return rec.Text
}

// scanStreamLog reads a session's stream log for two things: the newest ACP
// session id it records (on a session/update, or a session/new response), and
// whether a turn has ended (a response carrying a stopReason) — for a one-shot
// session, which has exactly one turn, that means its work is over. A missing
// log yields "" and false.
func scanStreamLog(path string) (sessionID string, turnEnded bool) {
	if path == "" {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var fr struct {
				ID     *json.RawMessage `json:"id"`
				Method string           `json:"method"`
				Params struct {
					SessionID string `json:"sessionId"`
				} `json:"params"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(line, &fr) == nil {
				var res struct {
					SessionID string `json:"sessionId"`
				}
				switch {
				case fr.Params.SessionID != "":
					sessionID = fr.Params.SessionID
				case fr.ID != nil && fr.Method == "" && json.Unmarshal(fr.Result, &res) == nil && res.SessionID != "":
					sessionID = res.SessionID
				}
				if fr.ID != nil && fr.Method == "" {
					if _, ok := turnStopReason(fr.Result); ok {
						turnEnded = true
					}
				}
			}
		}
		if err != nil {
			return sessionID, turnEnded
		}
	}
}

// startingSessionStale reports whether a session.StatusStarting session s has
// sat past acpStartingGracePeriod with no live backing sandbox — the case a
// wrapper that crashed or hung between writing StatusStarting and either
// creating the sandbox or reaching StatusRunning leaves behind (see
// acpwrapper.Run: the write at StatusStarting happens before ensureSandbox is
// ever called). Before the grace period elapses this always returns false: a
// cold sandbox boot legitimately has no sandbox yet, and reaping on that
// window alone would kill a session that is starting exactly as designed.
//
// Once past the grace period, a session with no recorded SandboxName at all
// can never be confirmed alive (there is nothing to probe) and is treated as
// stale. Otherwise the sandbox is probed the same way watchOneACPSession
// probes a running session's: confirmed gone (alive=false, err=nil) is stale;
// confirmed alive, or an inconclusive probe (err != nil), is not — a flaky
// `sbx ls` must never reap a session that might still be legitimately
// starting.
func startingSessionStale(ctx context.Context, probe sandboxProbe, s session.Session) bool {
	if time.Since(s.CreatedAt) <= acpStartingGracePeriod {
		return false
	}
	if s.SandboxName == "" {
		return true
	}
	if probe == nil {
		return false
	}
	alive, err := probe(ctx, s.SandboxName)
	return err == nil && !alive
}

// cleanupDeadSession reclaims a session whose sandbox is gone: it removes the
// orphaned directory (session.json, socket, log) and emits acpTabRemoved so the
// dead tab disappears. Removal is best-effort; the parent watcher's reaper also
// emits acpTabRemoved once the directory is gone, and the model's remove is
// idempotent, so a duplicate is harmless.
func cleanupDeadSession(ctx context.Context, out chan<- acpTabEvent, store session.Store, id string) {
	_ = store.Remove(id)
	emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
}

// failureText is the message a failed-to-start session's tab shows: the
// wrapper's recorded error, or a generic line for a record without one.
func failureText(s session.Session) string {
	if e := strings.TrimSpace(s.Error); e != "" {
		return e
	}
	return "session failed before the agent started (no error recorded; see acp-wrapper.log)"
}

// acpTabTitle is the label shown on a session's tab. The session id already
// encodes the kind and task/branch (e.g. "task-first", "planning-feat-x"), which
// is the most useful at-a-glance handle, so it is used directly.
func acpTabTitle(s session.Session) string {
	return s.ID
}

// emitACP sends ev on out unless ctx is done, so a watcher shutting down never
// blocks on (or sends past the close of) the channel.
func emitACP(ctx context.Context, out chan<- acpTabEvent, ev acpTabEvent) {
	select {
	case out <- ev:
	case <-ctx.Done():
	}
}
