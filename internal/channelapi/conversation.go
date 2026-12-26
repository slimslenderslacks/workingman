package channelapi

// ConversationKindWolf marks a ConversationTarget that points at a wolf
// agent session.
const ConversationKindWolf = "wolf"

// ConversationKindSleepyHead marks a ConversationTarget that points at the
// sleepy-head agent session.
const ConversationKindSleepyHead = "sleepy-head"

// ConversationKindPostOffice marks a ConversationTarget that points at a
// post-office message; SessionKey is the message id ("msg_…"), and a reply is
// an answer to that request rather than a prompt for an agent.
const ConversationKindPostOffice = "post-office"

// ConversationTarget is what an outbound notification is a conversation
// with: the agent session a reply to that notification should be routed to.
type ConversationTarget struct {
	// Kind is the sort of agent ("wolf").
	Kind string `json:"kind"`
	// WorkStream is the human label of the project / work stream, the same
	// "<work-stream>" shown in the notification text.
	WorkStream string `json:"work_stream,omitempty"`
	// ProjectPath is the absolute path of the project.yaml the session serves.
	ProjectPath string `json:"project_path,omitempty"`
	// SessionKey is the daemon's session-map key for the session (for a wolf,
	// "<project path>#wolf").
	SessionKey string `json:"session_key"`
	// SessionID is the launcher's name for the live session (the terminal
	// tab session / ACP session name), which changes on every relaunch and so
	// tells a stale entry from the current session.
	SessionID string `json:"session_id,omitempty"`
}

// ConversationIndex maps the ID a channel assigned to an outbound message
// back to the conversation it started, so an inbound reply-to can be routed
// to the right agent session. Implementations are safe for concurrent use.
type ConversationIndex interface {
	// Register records that messageID, sent on channel, belongs to target.
	Register(channel, messageID string, target ConversationTarget) error
	// Lookup returns the target registered for the message, if any.
	Lookup(channel, messageID string) (ConversationTarget, bool)
}
