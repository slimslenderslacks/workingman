// Package channelapi is the messaging-channel contract: the Channel interface
// and the message, route and conversation types shared by the channels, the
// daemon and the post-office Dispatcher.
//
// Role: shared
//
// It holds types and small helpers only, and imports nothing but the
// standard library. It exists so that internal/daemon and internal/postoffice
// can send through channels and record conversations without linking
// internal/channels (its config loader, Registry and Notifier). The
// implementations stay there: internal/channels re-exports every identifier
// here as an alias (channels.Channel is channelapi.Channel), so either name
// can be used.
//
// [ConversationTarget] is persisted as JSON in the conversation index file,
// and [Route] is decoded from channels.yaml, so their field tags are an
// on-disk format.
//
// # Key types
//
//   - [Channel] — one bidirectional transport; implemented by the concrete
//     channels under internal/channels, run by channels.Registry.
//   - [InboundMessage] / [OutboundMessage] / [InboundHandler] — what a channel
//     receives and sends, and the callback it hands inbound messages to.
//   - [Chunker], [Typer], [Resolver] / [Resolution], [HomeChatter] — optional
//     channel capabilities, probed with a type assertion.
//   - [Route] / [SendResult] — one topic route, and the outcome of delivering
//     to it.
//   - [ConversationIndex] / [ConversationTarget] — maps a channel message ID to
//     the agent session (or, kind [ConversationKindPostOffice], the
//     post-office request) it belongs to; written by the daemon and the
//     Dispatcher, read by the router. channels.FileConversationIndex
//     implements it.
//
// # Collaborators
//
// Used by internal/channels (aliases, Registry, the transports),
// internal/daemon (topic notifications and the conversations they start) and
// internal/postoffice (the Dispatcher). See docs/explanation/channels.md and
// docs/research/component-decoupling.md.
package channelapi
