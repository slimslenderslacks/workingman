package postoffice

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Session prompts: a message whose recipient is "session:<session-id>" is a
// prompt for that live ACP session. The daemon delivers it into the
// session's agent.sock as a new session/prompt turn and records the outcome
// with Store.Claim (DeliveredResolution, RejectedResolution); expiry works
// as for any message.
//
// A session prompt is a request, not a notification (SessionPromptKind):
// a notification gives its sender no way to learn what happened to it,
// while a request lets the sender wait_for_response or check_response for
// "delivered" or "rejected" (with the reason), and cancel_request a prompt
// that has not been delivered yet. Nobody answers it: its terminal states
// are OutcomeDelivered, OutcomeRejected, OutcomeCancelled and
// OutcomeExpired (Message.Allows).
const (
	// RecipientSessionPrefix starts a session-prompt recipient.
	RecipientSessionPrefix = "session:"
	// SessionPromptKind is the kind every session prompt is sent as.
	SessionPromptKind = KindRequest
	// DefaultSessionPromptExpiry is a session prompt's default expiry: a
	// "please continue" that has not been delivered within the hour is
	// stale.
	DefaultSessionPromptExpiry = time.Hour
	// MaxSessionID bounds a session id in a recipient.
	MaxSessionID = 200
)

// Outcomes of a session prompt, recorded by the daemon.
const (
	OutcomeDelivered Outcome = "delivered" // written into the session as a session/prompt turn
	OutcomeRejected  Outcome = "rejected"  // not delivered; Resolution.Reason says why
)

// ResponderDaemon and ViaACP name the daemon's delivery of a session prompt
// in its resolution.
const (
	ResponderDaemon = "daemon"
	ViaACP          = "acp"
)

// Agent kinds and sandboxes the session-prompt sender rule names. They are
// agent.Kind strings and runner sandbox names, spelled out here so this
// package does not import either.
const (
	AgentWolf              = "wolf"
	AgentWorkingman        = "workingman"
	SandboxWorkingmanAgent = "workingman-agent"
)

// OperatorSender is the sender the daemon records for a message the human
// operator sends (from the TUI or GUI). No post-office caller can resolve
// to it: Agent "operator" is not an agent kind.
var OperatorSender = Sender{Agent: RecipientOperator, Sandbox: RecipientOperator}

// ErrInvalidSessionID is returned for a malformed session id.
var ErrInvalidSessionID = errors.New("postoffice: invalid session id")

// SessionRecipient returns the recipient that addresses session id.
func SessionRecipient(id string) string { return RecipientSessionPrefix + strings.TrimSpace(id) }

// IsSessionRecipient reports whether r uses the session-prompt form,
// whether or not its id is valid.
func IsSessionRecipient(r string) bool {
	r = strings.TrimSpace(r)
	return len(r) >= len(RecipientSessionPrefix) && strings.EqualFold(r[:len(RecipientSessionPrefix)], RecipientSessionPrefix)
}

// ParseSessionRecipient returns the session id r addresses. ok is false when
// r is not a session recipient or its id is invalid (ValidSessionID). The
// prefix is matched in any case; the id is kept as it is, but trimmed.
func ParseSessionRecipient(r string) (id string, ok bool) {
	if !IsSessionRecipient(r) {
		return "", false
	}
	id = strings.TrimSpace(strings.TrimSpace(r)[len(RecipientSessionPrefix):])
	if ValidSessionID(id) != nil {
		return "", false
	}
	return id, true
}

// ValidSessionID checks id against internal/session's rules (non-empty, a
// single path segment: not "." or "..", no '/' or '\'), and, since it
// travels in a recipient, also refuses whitespace, control characters and
// ids longer than MaxSessionID bytes. Session ids are "<kind>-<task or
// branch>", e.g. "task-build-gdoc-sync-tool".
func ValidSessionID(id string) error {
	switch {
	case id == "":
		return fmt.Errorf("%w: id is required", ErrInvalidSessionID)
	case len(id) > MaxSessionID:
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidSessionID, MaxSessionID)
	case id == "." || id == ".." || strings.ContainsAny(id, `/\`):
		return fmt.Errorf("%w %q: must be a single path segment", ErrInvalidSessionID, id)
	case strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0:
		return fmt.Errorf("%w %q: contains whitespace or control characters", ErrInvalidSessionID, id)
	}
	return nil
}

// ToSession returns the session id the message is a prompt for, if any.
func (m Message) ToSession() (string, bool) { return ParseSessionRecipient(m.Recipient) }

// Allows reports whether outcome is a valid terminal state for the message:
// its kind's outcomes, except that a session prompt is delivered or
// rejected rather than answered.
func (m Message) Allows(o Outcome) bool {
	if _, ok := m.ToSession(); ok && m.Kind == SessionPromptKind {
		return o == OutcomeDelivered || o == OutcomeRejected || o == OutcomeCancelled || o == OutcomeExpired
	}
	return m.Kind.Allows(o)
}

// DeliveredResolution is the daemon's claim for session prompt id once it
// has been written into the session.
func DeliveredResolution(id string) Resolution {
	return Resolution{ID: id, Outcome: OutcomeDelivered, Responder: &Responder{Kind: ResponderDaemon, Via: ViaACP}}
}

// RejectedResolution is the daemon's claim for session prompt id when it
// will not deliver it, with the reason the sender sees (cut to MaxReason).
func RejectedResolution(id, reason string) Resolution {
	return Resolution{ID: id, Outcome: OutcomeRejected, Reason: strings.TrimSpace(reason),
		Responder: &Responder{Kind: ResponderDaemon, Via: ViaACP}}
}

// MaySendSessionPrompt reports whether sender may prompt another session:
// the operator (OperatorSender), the wolf (agent kind wolf), and the
// workingman agent (agent kind workingman in sandbox workingman-agent).
// extra names further agent kinds or sandbox names that are allowed. post-office
// checks it at send time; the daemon re-checks it at delivery.
func MaySendSessionPrompt(sender Sender, extra []string) bool {
	switch {
	case sender == OperatorSender:
		return true
	case sender.Agent == AgentWolf:
		return true
	case sender.Agent == AgentWorkingman && sender.Sandbox == SandboxWorkingmanAgent:
		return true
	}
	return slices.ContainsFunc(extra, func(e string) bool {
		e = strings.TrimSpace(e)
		return e != "" && (e == sender.Agent || e == sender.Sandbox)
	})
}
