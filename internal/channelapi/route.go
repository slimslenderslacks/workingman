package channelapi

import "time"

// WildcardTopic on a route matches any topic that has no exact-topic route.
const WildcardTopic = "*"

// DefaultWolfStartInterval is the default minimum gap between two "wolf is
// running" messages for the same work stream.
const DefaultWolfStartInterval = 10 * time.Minute

// Route sends messages tagged with Topic to Chat on Channel. A topic may have
// several routes; each receives the message.
type Route struct {
	Topic   string `yaml:"topic"`
	Channel string `yaml:"channel"`
	Chat    string `yaml:"chat"`
	// Notify, when false, keeps post-office *notifications* off this route;
	// it still receives requests. Unset means true. Other senders ignore it.
	Notify *bool `yaml:"notify,omitempty"`
}

// Key is the route without its options: what identifies it, for comparisons
// and duplicate checks.
func (r Route) Key() Route { return Route{Topic: r.Topic, Channel: r.Channel, Chat: r.Chat} }

// Notifies reports whether the route receives post-office notifications.
func (r Route) Notifies() bool { return r.Notify == nil || *r.Notify }

// SendResult is the outcome of delivering to one route.
type SendResult struct {
	Route     Route
	MessageID string
	Err       error
}
