package channelapi

import (
	"context"
	"strings"
	"time"
)

// Channel is one bidirectional messaging transport.
//
// Start must return promptly once the channel is ready (connected, webhook
// listener bound, …) and then deliver inbound messages to the handler from
// its own goroutines until ctx is cancelled or Close is called. Send must be
// safe for concurrent use. Close releases resources and must be idempotent.
type Channel interface {
	// Name is the unique instance name from the config (e.g. "whatsapp"),
	// not the transport type.
	Name() string
	Start(ctx context.Context, h InboundHandler) error
	// Send delivers msg and returns the transport's message ID for it.
	Send(ctx context.Context, msg OutboundMessage) (messageID string, err error)
	Close() error
}

// InboundHandler receives messages arriving on a channel. Implementations
// must not block for long; channels.Registry recovers handler panics so a bad
// handler cannot take down a channel's receive loop.
type InboundHandler func(ctx context.Context, msg InboundMessage)

// InboundMessage is a message received from a chat.
type InboundMessage struct {
	Channel    string // channel instance name; channels.Registry fills it in if empty
	ChatID     string
	SenderID   string
	SenderName string
	MessageID  string
	ReplyToID  string
	Text       string
	Timestamp  time.Time
}

// OutboundMessage is a message to send to a chat.
type OutboundMessage struct {
	ChatID    string
	Text      string
	ReplyToID string
	// Topic is a free-form tag ("wolf", "workingman", "daemon"). Channels
	// with thread support may use it to pick a thread; channels without
	// (WhatsApp) render it as a "[wolf]" style prefix via FormatTopic.
	Topic string
}

// FormatTopic renders text with a "[topic] " prefix, for channels that have
// no threads. An empty topic returns text unchanged.
func FormatTopic(topic, text string) string {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return text
	}
	return "[" + topic + "] " + text
}

// Chunker is implemented by channels that want long text split by the sender
// rather than inside Send: the inbound-message router sends each returned piece
// as its own message. Channels that already split inside Send (WhatsApp Cloud)
// do not implement it and receive the whole reply.
type Chunker interface {
	ChunkMessage(text string) []string
}

// Typer is implemented by channels that can show a "typing…" indicator in a
// chat. It is best effort; the router ignores errors.
type Typer interface {
	Typing(ctx context.Context, chatID string) error
}

// Resolution tells a Resolver how a post-office message it carried was closed.
type Resolution struct {
	// Outcome is the terminal state: "answered", "cancelled" or "expired".
	Outcome string
	// Via is the channel (or "tui") that answered; empty when none did.
	Via string
	// Note is the closing note the Dispatcher would otherwise send as a reply
	// ("✅ Answered via tui: …"). A Resolver may post it as-is.
	Note string
}

// Resolver lets a channel mark a previously sent message as closed. The
// post-office Dispatcher uses it instead of a plain reply when available
// (Slack: a thread reply plus a reaction on the original message).
type Resolver interface {
	Resolve(ctx context.Context, chatID, messageID string, r Resolution) error
}

// HomeChatter is implemented by channels that know, from their own options,
// the chat their owner is reached at (Slack: options.channel; Signal: the
// first allow_from number, or the account for note-to-self; WhatsApp: the
// first self_ids / allow_from entry). channels.Registry falls back to it when a
// broadcast has no route to the channel (see channels.Registry.BroadcastRoutes).
type HomeChatter interface {
	HomeChat() string
}
