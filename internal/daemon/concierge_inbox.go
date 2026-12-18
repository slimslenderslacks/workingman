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

// Concierge inbox nudge (schedulable-sandboxes.md §6, concierge.md §5a).
//
// The concierge is a human-driven ACP session: it calls next_message only
// when a turn tells it to. The daemon watches post-office for
//
//   - new mail: open messages addressed to the concierge recipient
//     (mcpserver.RecipientConcierge) that it has not received (ReceivedAt
//     unset), not expired and not claimed;
//   - answered requests: the concierge's own requests (sent from
//     runner.ConciergeSandbox) that closed, other than by its own
//     cancelling, since the watcher started;
//
// and, while the concierge is live, queues one nudge turn into its session
// through the session prompt queue (sessionPrompter.nudge, session_prompt.go):
// after any queued session prompts, never during the opening turn, only when
// the session is idle, and at most once per conciergeNudgeMinInterval. There
// is never more than one nudge waiting; its text is computed when it is sent,
// and a nudge with nothing left to say (the concierge took the mail
// meanwhile) is dropped. Every message or done record a nudge was queued for
// is remembered and does not trigger again; mail that arrives while the
// concierge is not summoned waits, and a fresh concierge session starts with
// nothing remembered, so it is nudged once after its opening turn. There are
// no reminders: a human is in this conversation.
//
// Audit: concierge_nudge_queued (new, answered, from), concierge_nudge_sent,
// concierge_nudge_dropped (reason), concierge_nudge_error (err). Bodies are
// never logged.

const (
	conciergeNudgeEvent       = "concierge_nudge"
	conciergeNudgeMinInterval = 10 * time.Second
	maxConciergeNudgeNames    = 5
)

// conciergeInbox is the nudge watcher's state.
type conciergeInbox struct {
	d     *Daemon
	p     *sessionPrompter
	store *postoffice.Store
	since time.Time // requests closed before this are not news
	gap   time.Duration

	mu sync.Mutex
	// session identifies the concierge session seen is for.
	session string
	// seen holds the message and done ids a nudge was queued for.
	seen map[string]bool
	// told holds the done ids a sent nudge counted.
	told     map[string]bool
	lastSent time.Time
}

// beginConciergeInbox starts the nudge watcher over p's store. It is a no-op
// without the concierge feature.
func (d *Daemon) beginConciergeInbox(ctx context.Context, p *sessionPrompter) {
	if d.concierge == nil {
		return
	}
	c := &conciergeInbox{
		d: d, p: p, store: p.store, since: time.Now(),
		gap:  orDefaultDuration(d.sessionPrompts.nudgeGap, conciergeNudgeMinInterval),
		seen: map[string]bool{}, told: map[string]bool{},
	}
	if !d.beginHandler() {
		return
	}
	// The watch starts before the first scan so nothing in between is lost.
	changes := p.store.Watch(ctx, p.poll, postoffice.DirInbox, postoffice.DirDone)
	go func() {
		defer d.handlers.Done()
		// A summon changes nothing in post-office: liveness is polled.
		tick := time.NewTicker(p.poll)
		defer tick.Stop()
		for {
			c.scan()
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

// conciergeMail is what post-office holds for the concierge.
type conciergeMail struct {
	unreceived []postoffice.Message
	answered   []postoffice.DoneRecord
}

// conciergeMailIn reads the store: new mail, and the concierge's requests
// closed at or after since.
func conciergeMailIn(store *postoffice.Store, now, since time.Time) (conciergeMail, error) {
	var mail conciergeMail
	open, err := store.ListOpen()
	if err != nil {
		return mail, err
	}
	for _, m := range open {
		if m.Recipient != mcpserver.RecipientConcierge || m.ReceivedAt != nil || m.Expired(now) {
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
	for _, r := range done {
		if r.From.Sandbox != runner.ConciergeSandbox || r.Kind != postoffice.KindRequest ||
			r.Resolution.Outcome == postoffice.OutcomeCancelled || r.Resolution.At.Before(since) {
			continue
		}
		mail.answered = append(mail.answered, r)
	}
	return mail, nil
}

// scan queues a nudge when the live concierge has mail it was not nudged
// about.
func (c *conciergeInbox) scan() {
	cur, live := c.d.ConciergeSession()
	if !live {
		return // marks nothing: the mail is news to the next session
	}
	mail, err := conciergeMailIn(c.store, time.Now(), c.since)
	if err != nil {
		c.d.audit.Log(conciergeNudgeEvent+"_error", "err", err.Error())
		return
	}
	c.mu.Lock()
	if key := cur.ID + "@" + cur.StartedAt.Format(time.RFC3339Nano); key != c.session {
		c.session, c.seen = key, map[string]bool{}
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
	queued := c.p.nudge(cur.ID, sessionNudge{text: c.text, event: conciergeNudgeEvent, notBefore: notBefore})
	// Marked whether or not a nudge was queued: one already waiting computes
	// its text when sent, so it covers these too.
	c.mu.Lock()
	for _, id := range fresh {
		c.seen[id] = true
	}
	c.mu.Unlock()
	if queued {
		c.d.audit.Log(conciergeNudgeEvent+"_queued",
			"target", cur.ID,
			"new", strconv.Itoa(len(newMail)),
			"answered", strconv.Itoa(len(newAnswered)),
			"from", strings.Join(mailSenders(newMail), ", "))
	}
}

// text is the nudge's text at send time: all mail still unreceived, and the
// closed requests no earlier nudge counted. false means there is neither.
func (c *conciergeInbox) text() (string, bool) {
	now := time.Now()
	mail, err := conciergeMailIn(c.store, now, c.since)
	if err != nil {
		c.d.audit.Log(conciergeNudgeEvent+"_error", "err", err.Error())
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
	return conciergeNudgeText(mail.unreceived, answered), true
}

// conciergeNudgeText renders the nudge; see schedulable-sandboxes.md §6.3.
// Parts with a zero count are left out, and no body is quoted.
func conciergeNudgeText(mail []postoffice.Message, answered []postoffice.DoneRecord) string {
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
// maxConciergeNudgeNames, marking the cut with "…".
func capNames(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if len(out) == maxConciergeNudgeNames {
			return append(out, "…")
		}
		out = append(out, n)
	}
	return out
}
