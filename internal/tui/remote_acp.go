package tui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/session"
)

// The ACP tab view over the API: one tab per ACP session the daemon lists
// (GET /sessions), each attached through the daemon's session relay (GET
// /sessions/{sid}/acp) rather than by dialing the session's agent.sock,
// which may not even be on this machine. The relay's rules hold: it never
// sends an opening prompt (the daemon primes sessions), a one-shot session
// is only observed, and only a session the relay calls interactive takes
// typed messages, one turn at a time — what is typed while a turn runs
// waits for it to end, as on the file backend.

// remoteSession is the part of a session resource the tab view needs.
type remoteSession struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Persistent  bool   `json:"persistent"`
	PromptCount int    `json:"prompt_count"`
	Error       string `json:"error"`
	ACP         *struct {
		Status string `json:"status"`
	} `json:"acp"`
}

// relayConn is the part of *api.RelayConn a tab drives.
type relayConn interface {
	Hello() api.RelayHello
	Next(ctx context.Context) (api.RelayMessage, error)
	Prompt(ctx context.Context, text string) error
	Close() error
}

// relayDialer attaches to a session's relay.
type relayDialer func(ctx context.Context, id string, opts api.RelayOptions) (relayConn, error)

// clientRelayDialer is the relay dialer of c.
func clientRelayDialer(c *api.Client) relayDialer {
	return func(ctx context.Context, id string, opts api.RelayOptions) (relayConn, error) {
		rc, err := c.DialRelay(ctx, id, opts)
		if err != nil {
			return nil, err
		}
		return rc, nil
	}
}

// remoteACPRecheck is how often the tab view lists the sessions without a
// session event to say so, to catch a session.json status change (starting
// to running) the event stream did not carry.
const remoteACPRecheck = 5 * time.Second

// A typed message the relay refuses because it is not connected to the
// session yet (it attaches upstream after the client does) is sent again
// every remoteACPPromptRetry for up to remoteACPPromptWait, rather than
// dropped.
const (
	remoteACPPromptRetry = 100 * time.Millisecond
	remoteACPPromptWait  = 5 * time.Second
)

// remoteACP is the tab view's watcher over the API.
type remoteACP struct {
	list func(ctx context.Context) ([]remoteSession, error)
	dial relayDialer
	// retry is the pause before re-attaching a relay that dropped.
	retry time.Duration

	mu        sync.Mutex
	dismissed map[string]bool
}

// dismiss forgets session id's tab: its relay is closed and it is not shown
// again.
func (r *remoteACP) dismiss(id string) {
	r.mu.Lock()
	r.dismissed[id] = true
	r.mu.Unlock()
}

func (r *remoteACP) isDismissed(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dismissed[id]
}

// watch lists the sessions now, on every receive from wake and every
// remoteACPRecheck, and keeps a tab per ACP session: a placeholder while it
// starts, a failure note when it failed to start, and a relay attachment
// while it runs. A session the daemon no longer lists loses its tab. The
// channel closes when ctx is done.
func (r *remoteACP) watch(ctx context.Context, wake <-chan struct{}) <-chan acpTabEvent {
	out := make(chan acpTabEvent)
	go func() {
		defer close(out)
		active := map[string]context.CancelFunc{}
		starting := map[string]bool{}
		failed := map[string]bool{}
		var wg sync.WaitGroup
		defer func() {
			for _, cancel := range active {
				cancel()
			}
			wg.Wait()
		}()
		tick := time.NewTicker(remoteACPRecheck)
		defer tick.Stop()
		for {
			if sessions, err := r.list(ctx); err == nil {
				seen := map[string]bool{}
				for _, s := range sessions {
					if s.ACP == nil || s.ID == "" {
						continue
					}
					id := s.ID
					seen[id] = true
					if r.isDismissed(id) {
						if cancel, ok := active[id]; ok {
							cancel()
							delete(active, id)
						}
						delete(starting, id)
						delete(failed, id)
						continue
					}
					if _, ok := active[id]; ok {
						continue
					}
					switch {
					case s.Status == string(session.StatusFailed) || s.ACP.Status == string(session.StatusFailed):
						delete(starting, id)
						if !failed[id] {
							failed[id] = true
							text := strings.TrimSpace(s.Error)
							if text == "" {
								text = "session failed before the agent started (no error recorded; see acp-wrapper.log)"
							}
							emitACP(ctx, out, acpTabEvent{kind: acpTabFailed, id: id, title: id, text: text})
						}
					case s.ACP.Status == string(session.StatusStarting):
						if !starting[id] {
							starting[id] = true
							emitACP(ctx, out, acpTabEvent{kind: acpTabStarting, id: id, title: id})
						}
					case s.ACP.Status == string(session.StatusRunning):
						delete(starting, id)
						wctx, cancel := context.WithCancel(ctx)
						active[id] = cancel
						wg.Add(1)
						go func(s remoteSession) {
							defer wg.Done()
							r.watchOne(wctx, out, s)
						}(s)
					}
				}
				for _, m := range []map[string]bool{starting, failed} {
					for id := range m {
						if !seen[id] {
							delete(m, id)
							if !r.isDismissed(id) {
								emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
							}
						}
					}
				}
				for id, cancel := range active {
					if !seen[id] {
						cancel()
						delete(active, id)
						if !r.isDismissed(id) {
							emitACP(ctx, out, acpTabEvent{kind: acpTabRemoved, id: id})
						}
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-tick.C:
			}
		}
	}()
	return out
}

// watchOne attaches to one running session's relay for as long as ctx
// lasts: it announces the tab, replays the session's stream log into it
// and follows it live, re-attaching after the last frame it saw when the
// relay drops (the daemon restarting, say). The session ending, or the
// relay refusing it, marks the tab disconnected.
func (r *remoteACP) watchOne(ctx context.Context, out chan<- acpTabEvent, s remoteSession) {
	id := s.ID
	mode := api.ModeObserve
	if s.Persistent {
		mode = api.ModeInteractive
	}
	announced := false
	var offset int64 = -1
	disconnect := func(err error) {
		if !announced {
			emitACP(ctx, out, acpTabEvent{kind: acpTabAdded, id: id, title: id})
		}
		emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: id, ev: acpclient.Event{State: acpclient.StateDisconnected, Err: err}})
	}
	for ctx.Err() == nil {
		opts := api.RelayOptions{Mode: mode}
		if offset >= 0 {
			opts.Replay = api.ReplayAfter(offset)
		}
		rc, err := r.dial(ctx, id, opts)
		if err != nil {
			var se *api.StatusError
			switch {
			case ctx.Err() != nil:
				return
			case errors.As(err, &se) && se.Status == http.StatusConflict && mode == api.ModeInteractive:
				// The relay takes no prompts for this session: watch it.
				mode = api.ModeObserve
				continue
			case errors.As(err, &se):
				disconnect(errors.New(api.Message(err)))
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(r.retry):
			}
			continue
		}
		interactive := rc.Hello().Mode == api.ModeInteractive
		if !announced {
			announced = true
			emitACP(ctx, out, acpTabEvent{kind: acpTabAdded, id: id, title: id, interactive: interactive})
		}
		emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: id, ev: acpclient.Event{State: acpclient.StateConnected}})
		ended, err := r.follow(ctx, out, id, rc, interactive, &offset)
		rc.Close()
		switch {
		case ctx.Err() != nil:
			return
		case ended == api.EndedDaemonStopping:
			// The session carries on; attach to the next daemon process.
		case ended != "" || errors.Is(err, io.EOF):
			disconnect(nil)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.retry):
		}
	}
}

// follow pumps one relay connection into the tab until it ends (returning
// the ended message's reason) or fails. Typed messages for an interactive
// session are sent as prompts, one per turn: one typed while a turn runs
// waits for the relay to report the turn idle.
func (r *remoteACP) follow(ctx context.Context, out chan<- acpTabEvent, id string, rc relayConn, interactive bool, offset *int64) (string, error) {
	type next struct {
		m   api.RelayMessage
		err error
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	msgs := make(chan next)
	go func() {
		for {
			m, err := rc.Next(rctx)
			select {
			case msgs <- next{m, err}:
			case <-rctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var inputs chan string
	if interactive {
		inputs = acpInputs.register(id)
		defer acpInputs.unregister(id, inputs)
	}
	running := false
	// pending is the typed message last sent until the relay reports its
	// turn running; one refused as not connected yet waits on resend.
	var (
		pending  string
		deadline time.Time
		resend   <-chan time.Time
	)
	// retry schedules pending to be sent again, unless it has waited long
	// enough.
	retry := func() bool {
		if pending == "" || time.Now().After(deadline) {
			return false
		}
		resend = time.After(remoteACPPromptRetry)
		return true
	}
	refused := func(why string) {
		pending, resend = "", nil
		emitACP(ctx, out, acpTabEvent{kind: acpTabPrompt, id: id, text: "⚠ not sent: " + why})
	}
	send := func() {
		if err := rc.Prompt(ctx, pending); err != nil {
			running = false
			if !errors.Is(err, api.ErrUnavailable) || !retry() {
				refused(err.Error())
			}
			return
		}
		// The relay reports the turn running shortly; until then the
		// next message waits as it would behind the turn.
		running = true
	}
	for {
		in := inputs
		if running || resend != nil {
			in = nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case text := <-in:
			pending, deadline = text, time.Now().Add(remoteACPPromptWait)
			send()
		case <-resend:
			resend = nil
			send()
		case n := <-msgs:
			if n.err != nil {
				return "", n.err
			}
			m := n.m
			switch m.T {
			case api.MsgReplay, api.MsgFrame:
				*offset = m.Offset
				if rec, ok := acpclient.ParsePromptRecord(m.Frame); ok {
					emitACP(ctx, out, acpTabEvent{kind: acpTabPrompt, id: id, text: recordedPromptText(rec)})
				} else if ev, ok := acpclient.ParseStreamFrame(m.Frame); ok {
					emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: id, ev: ev})
				}
			case api.MsgTurn:
				if m.State == api.TurnRunning {
					running = true
					// The relay took the pending message.
					pending = ""
					emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: id, ev: acpclient.Event{State: acpclient.StateStreaming}})
				} else {
					running = false
					if m.StopReason != "" {
						emitACP(ctx, out, acpTabEvent{kind: acpTabStream, id: id, ev: acpclient.Event{State: acpclient.StateCompleted, StopReason: m.StopReason}})
					}
				}
			case api.MsgError:
				// A refused prompt: the relay not connected to the session
				// yet is worth waiting out; any other refusal (a turn is
				// running, the session ended) goes, in the relay's words,
				// into the transcript.
				running = false
				if m.Code != api.CodeUnavailable || !retry() {
					refused(m.Message)
				}
			case api.MsgEnded:
				return m.Reason, nil
			}
		}
	}
}
