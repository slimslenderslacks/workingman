package daemon

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/runner"
)

// Recipient inbox nudges (schedulable-sandboxes.md §6, concierge.md §5a).
//
// The concierge and the workingman agent are human-driven ACP sessions and
// registered post-office recipients: each calls next_message only when a turn
// tells it to. For each of them (recipientInboxes) the daemon watches
// post-office for
//
//   - new mail: open messages addressed to the recipient that it has not
//     received (ReceivedAt unset), not expired and not claimed;
//   - answered requests: the recipient's own requests (sent from its
//     sandbox) that closed, other than by its own cancelling, since the
//     watcher started;
//
// and, while the recipient's session is live, queues one nudge turn into it
// through the session prompt queue (sessionPrompter.nudge, session_prompt.go):
// after any queued session prompts, never during the opening turn, only when
// the session is idle, and at most once per recipientNudgeMinInterval. There
// is never more than one nudge waiting; its text is computed when it is sent,
// and a nudge with nothing left to say (the recipient took the mail
// meanwhile) is dropped. Every message or done record a nudge was queued for
// is remembered and does not trigger again; mail that arrives while the
// session is not live waits, and a fresh session starts with nothing
// remembered, so it is nudged once after its opening turn. There are no
// reminders: a human is in these conversations.
//
// The Step-Up agent is a recipient too, but nobody drives it: its own driver
// gives it its turns (step_up.go).
//
// Audit, with <event> the recipient's prefix (concierge_nudge,
// workingman_nudge): <event>_queued (target, new, answered, from),
// <event>_sent, <event>_dropped (reason), <event>_error (err). Bodies are
// never logged.

const (
	recipientNudgeMinInterval = 10 * time.Second
	maxNudgeNames             = 5
)

// nudgeRecipient is one recipient the nudge watcher serves.
type nudgeRecipient struct {
	// name is the post-office recipient; sandbox the sandbox its own requests
	// are sent from.
	name, sandbox string
	// event is the audit prefix.
	event string
	// session returns the live session's id and start time, or false.
	session func() (id string, startedAt time.Time, ok bool)
	// preamble, when set, opens each nudge: the workingman agent's prompt
	// version line (prompt_reload.go).
	preamble func() string
}

// recipientInboxes are the recipients of d that get nudges: the concierge,
// with the concierge feature, and the workingman agent, when it is enabled.
func (d *Daemon) recipientInboxes() []nudgeRecipient {
	var out []nudgeRecipient
	if d.concierge != nil {
		out = append(out, nudgeRecipient{
			name: mcpserver.RecipientConcierge, sandbox: runner.ConciergeSandbox, event: "concierge_nudge",
			session: func() (string, time.Time, bool) {
				s, ok := d.ConciergeSession()
				return s.ID, s.StartedAt, ok
			},
		})
	}
	if d.workingman != nil {
		out = append(out, nudgeRecipient{
			name: mcpserver.RecipientWorkingmanAgent, sandbox: runner.WorkingmanAgentSandbox, event: "workingman_nudge",
			session: func() (string, time.Time, bool) {
				s, ok := d.WorkingmanAgentSession()
				return s.ID, s.StartedAt, ok
			},
			preamble: d.workingmanNudgePreamble,
		})
	}
	return out
}

// recipientInbox is the nudge watcher's state for one recipient.
type recipientInbox struct {
	nudgeRecipient
	d     *Daemon
	p     *sessionPrompter
	store *postoffice.Store
	since time.Time // requests closed before this are not news
	gap   time.Duration

	mu sync.Mutex
	// sessionKey identifies the session seen is for.
	sessionKey string
	// seen holds the message and done ids a nudge was queued for.
	seen map[string]bool
	// told holds the done ids a sent nudge counted.
	told     map[string]bool
	lastSent time.Time
}

// beginRecipientInboxes starts the nudge watcher over p's store. It is a
// no-op when no recipient gets nudges.
func (d *Daemon) beginRecipientInboxes(ctx context.Context, p *sessionPrompter) {
	var inboxes []*recipientInbox
	for _, r := range d.recipientInboxes() {
		inboxes = append(inboxes, &recipientInbox{
			nudgeRecipient: r, d: d, p: p, store: p.store, since: time.Now(),
			gap:  orDefaultDuration(d.sessionPrompts.nudgeGap, recipientNudgeMinInterval),
			seen: map[string]bool{}, told: map[string]bool{},
		})
	}
	if len(inboxes) == 0 || !d.beginHandler() {
		return
	}
	// The watch starts before the first scan so nothing in between is lost.
	changes := p.store.Watch(ctx, p.poll, postoffice.DirInbox, postoffice.DirDone)
	go func() {
		defer d.handlers.Done()
		// A summon or restart changes nothing in post-office: liveness is
		// polled.
		tick := time.NewTicker(p.poll)
		defer tick.Stop()
		for {
			for _, c := range inboxes {
				c.scan()
			}
			select {
			case <-ctx.Done():
				return
			case _, ok := <-changes:
				if !ok {
					return
				}
			case <-tick.C:
			}
		}
	}()
}

// recipientMail is what post-office holds for a recipient.
type recipientMail struct {
	unreceived []postoffice.Message
	answered   []postoffice.DoneRecord
}

// mailIn reads the store: new mail for r, and r's requests closed at or
// after since.
func (r nudgeRecipient) mailIn(store *postoffice.Store, now, since time.Time) (recipientMail, error) {
	var mail recipientMail
	open, err := store.ListOpen()
	if err != nil {
		return mail, err
	}
	for _, m := range open {
		if m.Recipient != r.name || m.ReceivedAt != nil || m.Expired(now) {
			continue
		}
		if _, claimed, _ := store.Claimed(m.ID); claimed {
			continue
		}
		mail.unreceived = append(mail.unreceived, m)
	}
	done, err := store.ListDone(since)
	if err != nil {
		return mail, err
	}
	for _, d := range done {
		if d.From.Sandbox != r.sandbox || d.Kind != postoffice.KindRequest ||
			d.Resolution.Outcome == postoffice.OutcomeCancelled || d.Resolution.At.Before(since) {
			continue
		}
		mail.answered = append(mail.answered, d)
	}
	return mail, nil
}

// scan queues a nudge when the live recipient has mail it was not nudged
// about.
func (c *recipientInbox) scan() {
	target, startedAt, live := c.session()
	if !live {
		return // marks nothing: the mail is news to the next session
	}
	mail, err := c.mailIn(c.store, time.Now(), c.since)
	if err != nil {
		c.d.audit.Log(c.event+"_error", "err", err.Error())
		return
	}
	c.mu.Lock()
	if key := target + "@" + startedAt.Format(time.RFC3339Nano); key != c.sessionKey {
		c.sessionKey, c.seen = key, map[string]bool{}
	}
	present := map[string]bool{}
	var fresh []string
	var newMail []postoffice.Message
	var newAnswered []postoffice.DoneRecord
	for _, m := range mail.unreceived {
		present[m.ID] = true
		if !c.seen[m.ID] {
			fresh = append(fresh, m.ID)
			newMail = append(newMail, m)
		}
	}
	for _, r := range mail.answered {
		present[r.ID] = true
		if !c.seen[r.ID] {
			fresh = append(fresh, r.ID)
			newAnswered = append(newAnswered, r)
		}
	}
	for id := range c.seen {
		if !present[id] {
			delete(c.seen, id)
		}
	}
	notBefore := c.lastSent.Add(c.gap)
	c.mu.Unlock()
	if len(fresh) == 0 {
		return
	}
	queued := c.p.nudge(target, sessionNudge{text: c.text, event: c.event, notBefore: notBefore})
	// Marked whether or not a nudge was queued: one already waiting computes
	// its text when sent, so it covers these too.
	c.mu.Lock()
	for _, id := range fresh {
		c.seen[id] = true
	}
	c.mu.Unlock()
	if queued {
		c.d.audit.Log(c.event+"_queued",
			"target", target,
			"new", strconv.Itoa(len(newMail)),
			"answered", strconv.Itoa(len(newAnswered)),
			"from", strings.Join(mailSenders(newMail), ", "))
	}
}

// text is the nudge's text at send time: all mail still unreceived, and the
// closed requests no earlier nudge counted. false means there is neither.
func (c *recipientInbox) text() (string, bool) {
	now := time.Now()
	mail, err := c.mailIn(c.store, now, c.since)
	if err != nil {
		c.d.audit.Log(c.event+"_error", "err", err.Error())
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	present := map[string]bool{}
	var answered []postoffice.DoneRecord
	for _, r := range mail.answered {
		present[r.ID] = true
		if !c.told[r.ID] {
			answered = append(answered, r)
		}
	}
	for id := range c.told {
		if !present[id] {
			delete(c.told, id)
		}
	}
	if len(mail.unreceived) == 0 && len(answered) == 0 {
		return "", false
	}
	for _, r := range answered {
		c.told[r.ID] = true
	}
	c.lastSent = now
	text := nudgeText(mail.unreceived, answered)
	if c.preamble != nil {
		text = c.preamble() + text
	}
	return text, true
}

// nudgeText renders the nudge; see schedulable-sandboxes.md §6.3.
// Parts with a zero count are left out, and no body is quoted.
func nudgeText(mail []postoffice.Message, answered []postoffice.DoneRecord) string {
	var parts []string
	if n := len(mail); n > 0 {
		parts = append(parts, fmt.Sprintf("%d new post-office message(s) (from %s)", n, strings.Join(mailSenders(mail), ", ")))
	}
	if n := len(answered); n > 0 {
		var to []string
		for _, r := range answered {
			to = append(to, r.Recipient)
		}
		noun := "request"
		if n > 1 {
			noun = "requests"
		}
		parts = append(parts, fmt.Sprintf("%d answered %s of yours (to %s)", n, noun, strings.Join(capNames(to), ", ")))
	}
	return "You have " + strings.Join(parts, " and ") +
		": call next_message with timeout_seconds 0 until it returns empty, check_response for your open requests, handle them, then end your turn."
}

// mailSenders is the de-duplicated, capped list of mail's senders.
func mailSenders(mail []postoffice.Message) []string {
	var from []string
	for _, m := range mail {
		from = append(from, m.From.Display())
	}
	return capNames(from)
}

// capNames de-duplicates names, keeping their order, and cuts the list at
// maxNudgeNames, marking the cut with "…".
func capNames(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if len(out) == maxNudgeNames {
			return append(out, "…")
		}
		out = append(out, n)
	}
	return out
}
