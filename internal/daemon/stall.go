package daemon

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
)

// Stalled sessions.
//
// A session whose opening turn ends in an auth or API error (an expired
// token, "Authentication required", an overloaded or failing API, a rate
// limit) has not failed at its work: the agent is up, its conversation is
// intact, and a later "please continue" turn can pick it up once the cause
// clears. Left alone, the primer's end-of-turn disconnect would end a
// one-shot session there (the wrapper runs --exit-when-empty), losing that
// conversation; and a TUI watcher observing the daemon's turn never sees it
// end, because an error answer carries no stopReason, so it held the session
// open by accident instead, idle until the reaper killed it.
//
// So the primer holds such a session deliberately. It keeps its attachment
// open for a bounded grace period (WithStallGrace) and marks the session
// stalled — in the snapshot, and for SessionStalled — so another client can
// send it a resume turn. It lets go when it sees a later turn on the session
// end normally (session_unstalled why=resumed), when the grace period runs out
// (session_stall_expired), when the session ends (session_unstalled
// why=session_gone), or when the daemon stops. A resume turn that fails again
// (session_stall_turn_failed) restarts the grace period. The reaper does not
// idle-reap a stalled session (strandedVerdict).
//
// Other turn errors keep the plain end-of-turn disconnect.

// defaultStallGrace is how long the primer holds a stalled session open for a
// resume turn when WithStallGrace is not given.
const defaultStallGrace = 2 * time.Hour

// Stall reasons: classifyTurnError's categories, recorded as stalled_reason.
const (
	stallReasonAuth       = "auth"
	stallReasonRateLimit  = "rate_limit"
	stallReasonOverloaded = "overloaded"
	stallReasonAPIError   = "api_error"
)

// WithStallGrace sets how long the primer keeps a session whose opening turn
// ended in an auth/API error attached, waiting for a resume turn, before it
// lets the session end (default 2h). d <= 0 keeps the default.
func WithStallGrace(d time.Duration) Option {
	return func(dm *Daemon) { dm.stallGrace = d }
}

// StallInfo describes a stalled session: one whose last turn ended in an
// auth/API error and which the daemon is holding open for a resume turn.
type StallInfo struct {
	// Reason is the error's category: "auth", "rate_limit", "overloaded" or
	// "api_error".
	Reason string
	// Err is the turn error as the primer saw it.
	Err string
	// At is when the turn failed; Until is when the hold expires.
	At    time.Time
	Until time.Time
}

// SessionStalled reports whether the session with ACP session id id is
// stalled, and how. A stalled session is live and idle between turns, so a
// prompt sent to it now runs as its next turn.
func (d *Daemon) SessionStalled(id string) (StallInfo, bool) {
	return d.stalls.get(id)
}

// stallTracker is the set of stalled sessions, keyed by session id. The zero
// value is ready to use.
type stallTracker struct {
	mu sync.Mutex
	m  map[string]StallInfo
}

func (t *stallTracker) get(id string) (StallInfo, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	info, ok := t.m[id]
	return info, ok
}

func (t *stallTracker) set(id string, info StallInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]StallInfo{}
	}
	t.m[id] = info
}

func (t *stallTracker) clear(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, id)
}

var (
	reStatus401     = regexp.MustCompile(`\b401\b`)
	reStatus429     = regexp.MustCompile(`\b429\b`)
	reStatus529     = regexp.MustCompile(`\b529\b`)
	reAPIError5xx   = regexp.MustCompile(`api error:?\s*5\d\d\b`)
	reHTTPStatus5xx = regexp.MustCompile(`\b5\d\d (internal server error|bad gateway|service unavailable|gateway timeout)\b`)
)

// classifyTurnError reports whether a turn error is an auth or API failure —
// one a later turn may get past once the token is refreshed or the API
// recovers — and its category. Anything else (a lost connection, a protocol
// error, a closed session) is not a stall.
func classifyTurnError(err error) (reason string, ok bool) {
	if err == nil {
		return "", false
	}
	msg := strings.ToLower(err.Error())
	switch {
	case reStatus429.MatchString(msg),
		strings.Contains(msg, "rate limit"),
		strings.Contains(msg, "rate_limit"),
		strings.Contains(msg, "too many requests"):
		return stallReasonRateLimit, true
	case reStatus529.MatchString(msg),
		strings.Contains(msg, "overloaded"):
		return stallReasonOverloaded, true
	case reStatus401.MatchString(msg),
		strings.Contains(msg, "token expired"),
		strings.Contains(msg, "token has expired"),
		strings.Contains(msg, "authentication required"),
		strings.Contains(msg, "authentication_error"),
		strings.Contains(msg, "authentication failed"),
		strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "invalid api key"),
		strings.Contains(msg, "invalid x-api-key"):
		return stallReasonAuth, true
	case reAPIError5xx.MatchString(msg),
		reHTTPStatus5xx.MatchString(msg),
		strings.Contains(msg, "api_error"):
		return stallReasonAPIError, true
	}
	return "", false
}

// resumedNormally reports whether a turn's stopReason means it ran to an end
// rather than failing again or being cut short.
func resumedNormally(stop string) bool {
	switch stop {
	case "", "error", "cancelled":
		return false
	}
	return true
}

// holdStalled keeps conv attached to the stalled session id after its opening
// turn failed with cause (category reason), until a later turn ends normally,
// the grace period expires, the session ends or the daemon stops; see the
// comment at the top of this file. It runs on prime's goroutine, whose
// deferred Close is the release.
func (d *Daemon) holdStalled(fields func(kv ...string) []string, id string, conv PrimeConversation, reason string, cause error) {
	// Subscribe first: Events records only from the first call on.
	events := conv.Events()
	grace := orDefaultDuration(d.stallGrace, defaultStallGrace)
	at := time.Now()
	info := StallInfo{Reason: reason, Err: cause.Error(), At: at, Until: at.Add(grace)}
	d.stalls.set(id, info)
	defer d.stalls.clear(id)
	d.audit.Log("session_stalled", fields("reason", reason, "err", info.Err, "grace", grace.String())...)

	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-timer.C:
			d.audit.Log("session_stall_expired", fields("reason", reason, "stalled_for", time.Since(at).Round(time.Second).String())...)
			return
		case ev, ok := <-events:
			if !ok || ev.Kind == acpchat.EventGone {
				if d.ctx.Err() == nil {
					d.audit.Log("session_unstalled", fields("why", "session_gone")...)
				}
				return
			}
			if ev.Kind != acpchat.EventTurnEnd {
				continue
			}
			if resumedNormally(ev.StopReason) {
				d.audit.Log("session_unstalled", fields("why", "resumed", "stop", ev.StopReason)...)
				return
			}
			// The resume turn failed too; whoever sent it is still at it, so
			// give them the full grace period again.
			info.Until = time.Now().Add(grace)
			d.stalls.set(id, info)
			timer.Reset(grace)
			d.audit.Log("session_stall_turn_failed", fields("stop", ev.StopReason)...)
		}
	}
}
