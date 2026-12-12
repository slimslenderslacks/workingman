package router

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/slimslenderslacks/work/internal/postoffice"
)

// DefaultResumeText is the session prompt /resume (and `orch session
// prompt`) sends when the operator gives no text: enough to restart an agent
// whose last turn ended in an API error.
const DefaultResumeText = "Please continue where you left off."

// SessionPromptPoster is the optional PostOffice capability behind /resume:
// writing a session prompt into the inbox. *postoffice.Store implements it.
type SessionPromptPoster interface {
	Put(m postoffice.Message) error
}

// LiveSessions is the optional Source capability behind /resume: the ids of
// the sessions the daemon is tracking, the only ones it delivers to. Without
// it /resume does not check the id and leaves that to the daemon, which
// rejects a prompt for an unknown session.
type LiveSessions interface {
	LiveSessionIDs() []string
}

// resumePollEvery is how often /resume looks for its prompt's outcome.
var resumePollEvery = 2 * time.Second

// maxListedSessions caps the session ids a /resume reply lists.
const maxListedSessions = 10

// cmdResume sends a session prompt from the operator to a live session:
// "/resume <session-id> [text]". It replies with the message id at once and
// with the outcome (delivered, rejected, expired) when the daemon records it.
func (r *Router) cmdResume(c *chat, args string) {
	id, text := args, ""
	if i := strings.IndexFunc(args, unicode.IsSpace); i >= 0 {
		id, text = args[:i], strings.TrimSpace(args[i:])
	}
	live, checked := r.liveSessionIDs()
	if id == "" {
		msg := "Usage: /resume <session-id> [text] – send a prompt into a live agent session (default: \"" + DefaultResumeText + "\")."
		if checked {
			msg += " " + sessionList(live)
		}
		r.notify(c, msg)
		return
	}
	if err := postoffice.ValidSessionID(id); err != nil {
		r.notify(c, fmt.Sprintf("%q is not a session id. Session ids look like task-build-gdoc-sync-tool.", id))
		return
	}
	if checked && !slices.Contains(live, id) {
		r.log("resume_unknown_session", c)
		r.notify(c, fmt.Sprintf("No live session %q. %s", id, sessionList(live)))
		return
	}
	poster, ok := r.cfg.PostOffice.(SessionPromptPoster)
	if !ok {
		r.notify(c, "post-office isn't available to this daemon, so I can't send session prompts.")
		return
	}
	if text == "" {
		text = DefaultResumeText
	}
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind:      postoffice.SessionPromptKind,
		From:      postoffice.OperatorSender,
		Recipient: postoffice.SessionRecipient(id),
		Subject:   fmt.Sprintf("Prompt from the operator (via %s)", c.channel),
		Body:      text,
	}, time.Now())
	if err == nil {
		err = poster.Put(m)
	}
	if err != nil {
		r.log("resume_error", c, "err", shorten(err.Error(), 200))
		r.notify(c, fmt.Sprintf("I couldn't queue the prompt (%s).", shorten(err.Error(), 120)))
		return
	}
	r.log("resume_queued", c, "id", m.ID, "target", id)
	r.notify(c, fmt.Sprintf("Queued #%s for %s (%s). It's delivered when the session is idle between turns; I'll tell you when it is.", m.ShortID(), id, m.ID))
	r.goFn(func() { r.reportResume(c, m) })
}

// liveSessionIDs returns the live session ids, sorted, and whether the
// Source can list them at all.
func (r *Router) liveSessionIDs() ([]string, bool) {
	ls, ok := r.cfg.Source.(LiveSessions)
	if !ok {
		return nil, false
	}
	ids := slices.Clone(ls.LiveSessionIDs())
	slices.Sort(ids)
	return ids, true
}

func sessionList(ids []string) string {
	switch {
	case len(ids) == 0:
		return "No sessions are live."
	case len(ids) > maxListedSessions:
		return fmt.Sprintf("Live sessions: %s, … (%d more).", strings.Join(ids[:maxListedSessions], ", "), len(ids)-maxListedSessions)
	}
	return "Live sessions: " + strings.Join(ids, ", ") + "."
}

// reportResume waits for the outcome of session prompt m and tells the chat.
// It gives up quietly when the router closes, and reports an expiry itself
// if nobody claims the prompt once it has expired (post-office not running).
func (r *Router) reportResume(c *chat, m postoffice.Message) {
	t := time.NewTicker(resumePollEvery)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		}
		_, res, err := r.cfg.PostOffice.Lookup(m.ID)
		switch {
		case errors.Is(err, postoffice.ErrNotFound):
			r.notify(c, fmt.Sprintf("#%s is no longer in the post-office; I can't tell whether it was delivered.", m.ShortID()))
			return
		case err != nil:
			continue // transient read error: try again
		case res != nil:
			r.log("resume_outcome", c, "id", m.ID, "outcome", string(res.Outcome))
			r.notify(c, resumeOutcomeText(m, *res))
			return
		case m.Expired(time.Now()):
			r.notify(c, resumeOutcomeText(m, postoffice.Resolution{ID: m.ID, Outcome: postoffice.OutcomeExpired}))
			return
		}
	}
}

// resumeOutcomeText is the chat's report of a session prompt's outcome.
func resumeOutcomeText(m postoffice.Message, res postoffice.Resolution) string {
	id, _ := m.ToSession()
	switch res.Outcome {
	case postoffice.OutcomeDelivered:
		return fmt.Sprintf("✅ #%s delivered to %s.", m.ShortID(), id)
	case postoffice.OutcomeRejected:
		reason := res.Reason
		if reason == "" {
			reason = "no reason given"
		}
		return fmt.Sprintf("❌ #%s for %s was rejected: %s.", m.ShortID(), id, strings.TrimSuffix(reason, "."))
	case postoffice.OutcomeExpired:
		return fmt.Sprintf("⌛ #%s for %s expired before the session was idle.", m.ShortID(), id)
	case postoffice.OutcomeCancelled:
		return fmt.Sprintf("#%s for %s was cancelled.", m.ShortID(), id)
	}
	return fmt.Sprintf("#%s for %s closed (%s).", m.ShortID(), id, res.Outcome)
}
