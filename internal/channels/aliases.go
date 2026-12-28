package channels

import "github.com/slimslenderslacks/work/internal/channelapi"

// The channel contract lives in internal/channelapi so that the daemon and
// the post-office Dispatcher can use it without importing this package. These
// aliases keep the channels.* names working for the transports, the router
// and cmd/orch.

type (
	Channel            = channelapi.Channel
	InboundHandler     = channelapi.InboundHandler
	InboundMessage     = channelapi.InboundMessage
	OutboundMessage    = channelapi.OutboundMessage
	Chunker            = channelapi.Chunker
	Typer              = channelapi.Typer
	Resolver           = channelapi.Resolver
	Resolution         = channelapi.Resolution
	HomeChatter        = channelapi.HomeChatter
	Route              = channelapi.Route
	SendResult         = channelapi.SendResult
	ConversationTarget = channelapi.ConversationTarget
	ConversationIndex  = channelapi.ConversationIndex
)

const (
	DefaultWolfStartInterval   = channelapi.DefaultWolfStartInterval
	WildcardTopic              = channelapi.WildcardTopic
	ConversationKindWolf       = channelapi.ConversationKindWolf
	ConversationKindSleepyHead = channelapi.ConversationKindSleepyHead
	ConversationKindPostOffice = channelapi.ConversationKindPostOffice
)

// FormatTopic renders text with a "[topic] " prefix; see channelapi.FormatTopic.
func FormatTopic(topic, text string) string { return channelapi.FormatTopic(topic, text) }
