package daemon

import (
	"context"
	"fmt"
	"strings"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/channelapi"
	"github.com/slimslenderslacks/work/internal/postoffice"
)

// Inbox arrival notices: when channels are enabled the daemon watches the
// post-office inbox and tells every open channel (topic postoffice.Topic,
// through ChannelBroadcaster when the sender has it) about each message that
// arrives after startup.
//
// Messages addressed to the operator are skipped: the post-office Dispatcher
// already sends those, with reply routing. What this adds is a heads-up for
// the rest of the inbox (agent-to-agent mail such as Step-Up requests).
// Subject and body are secret-redacted. Message IDs are not registered in the conversation index: a reply to such a
// notice has no operator-answerable request to map back to.

const (
	maxInboxSubjectRunes = 120
	maxInboxBodyRunes    = 300
)

// beginInboxNotify starts the inbox watcher on its own goroutine. It is a
// silent no-op without channels or a post-office directory; a store that
// cannot be opened is audit-logged and never fatal.
func (d *Daemon) beginInboxNotify(ctx context.Context) {
	c := d.channels
	if c == nil {
		return
	}
	dir := c.inboxDir
	if dir == "" {
		dir = d.postOfficeDir()
	}
	if dir == "" {
		return
	}
	store, err := postoffice.Open(dir)
	if err != nil {
		d.audit.Log("inbox_notify_error", "dir", dir, "err", err.Error())
		return
	}
	// Whatever is already in the inbox was not "newly arrived". Taken before
	// the watch starts so nothing in between is lost.
	seen := map[string]bool{}
	if open, err := store.ListOpen(); err == nil {
		for _, m := range open {
			seen[m.ID] = true
		}
	} else {
		d.audit.Log("inbox_notify_error", "dir", dir, "err", err.Error())
	}
	changes := store.Watch(ctx, c.inboxPoll, postoffice.DirInbox)
	c.inflight.Add(1)
	go func() {
		defer c.inflight.Done()
		defer func() {
			if r := recover(); r != nil {
				d.audit.Log("inbox_notify_error", "err", fmt.Sprintf("panic: %v", r))
			}
		}()
		for range changes {
			d.notifyNewInbox(store, seen)
		}
	}()
}

// notifyNewInbox rescans the inbox and sends one message per record not in
// seen, marking each seen first so it is notified exactly once however many
// Watch signals coalesced. seen is pruned to what is still in the inbox.
func (d *Daemon) notifyNewInbox(store *postoffice.Store, seen map[string]bool) {
	open, err := store.ListOpen()
	if err != nil {
		d.audit.Log("inbox_notify_error", "err", err.Error())
		return
	}
	present := make(map[string]bool, len(open))
	for _, m := range open {
		present[m.ID] = true
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if m.ToOperator() {
			continue
		}
		d.broadcastChannelTopic(postoffice.Topic, inboxArrivalText(m), "inbox_arrival", m.ID)
	}
	for id := range seen {
		if !present[id] {
			delete(seen, id)
		}
	}
}

// ChannelBroadcaster is the optional ChannelSender capability that reaches
// every open channel, not only the topic's routes (see
// channels.Registry.Broadcast). *channels.Registry implements it.
type ChannelBroadcaster interface {
	Broadcast(ctx context.Context, topic, text string) ([]channelapi.SendResult, error)
}

// broadcastChannelTopic is sendChannelTopic to every open channel when the
// sender is a ChannelBroadcaster.
func (d *Daemon) broadcastChannelTopic(topic, text, event, id string) {
	c := d.channels
	b, ok := c.sender.(ChannelBroadcaster)
	if !ok {
		d.sendChannelTopic(topic, text, event, id)
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, c.sendTimeout)
	defer cancel()
	results, err := safeSend(func() ([]channelapi.SendResult, error) { return b.Broadcast(ctx, topic, text) })
	d.logSendResults(results, err, event, id)
}

// inboxArrivalText renders the plain-text notice: kind, sender, subject and a
// truncated body.
func inboxArrivalText(m postoffice.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "📬 new %s from %s", m.Kind, m.From.Display())
	if m.Recipient != "" {
		fmt.Fprintf(&b, " to %s", m.Recipient)
	}
	if s := truncateRunes(audit.Redact(strings.Join(strings.Fields(m.Subject), " ")), maxInboxSubjectRunes); s != "" {
		fmt.Fprintf(&b, "\nSubject: %s", s)
	}
	if body := truncateRunes(audit.Redact(strings.Join(strings.Fields(m.Body), " ")), maxInboxBodyRunes); body != "" {
		fmt.Fprintf(&b, "\n%s", body)
	}
	return b.String()
}
