package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/channels"
	"github.com/slimslenderslacks/work/internal/postoffice"
)

type topicSend struct{ topic, text string }

// fakeSender records SendTopic calls and can fail or panic.
type fakeSender struct {
	mu    sync.Mutex
	sent  []topicSend
	err   error
	panic bool
}

func (f *fakeSender) SendTopic(_ context.Context, topic, text string) ([]channels.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panic {
		panic("boom")
	}
	f.sent = append(f.sent, topicSend{topic, text})
	if f.err != nil {
		return nil, f.err
	}
	return []channels.SendResult{{Route: channels.Route{Channel: "fake"}, MessageID: "1"}}, nil
}

func (f *fakeSender) texts() []topicSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]topicSend(nil), f.sent...)
}

func putInbox(t *testing.T, s *postoffice.Store, recipient, subject, body string) postoffice.Message {
	t.Helper()
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind:      postoffice.KindNotification,
		From:      postoffice.Sender{Sandbox: "sbx-1", Agent: "coder"},
		Recipient: recipient,
		Subject:   subject,
		Body:      body,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func startInboxNotify(t *testing.T, sender ChannelSender, store *postoffice.Store) (*Daemon, *safeBuf) {
	t.Helper()
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), WithChannels(sender, nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); d.channels.inflight.Wait() })
	d.ctx = ctx
	d.channels.inboxDir = store.Root
	d.channels.inboxPoll = 20 * time.Millisecond
	d.beginInboxNotify(ctx)
	return d, buf
}

func TestInboxArrivalNotifiesOnlyNewMessagesOnce(t *testing.T) {
	store, err := postoffice.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	putInbox(t, store, "step-up", "old", "already here at startup")
	fs := &fakeSender{}
	startInboxNotify(t, fs, store)

	long := strings.Repeat("x", 1000)
	putInbox(t, store, "step-up", "need network", long)
	eventually(t, "arrival notice", func() bool { return len(fs.texts()) >= 1 })
	putInbox(t, store, "step-up", "second", "two")
	eventually(t, "second notice", func() bool { return len(fs.texts()) >= 2 })
	time.Sleep(150 * time.Millisecond) // several polls: nothing is re-sent

	got := fs.texts()
	if len(got) != 2 {
		t.Fatalf("want 2 notices, got %d: %+v", len(got), got)
	}
	if got[0].topic != postoffice.Topic {
		t.Errorf("topic = %q", got[0].topic)
	}
	for _, want := range []string{"notification", "coder", "need network"} {
		if !strings.Contains(got[0].text, want) {
			t.Errorf("text %q lacks %q", got[0].text, want)
		}
	}
	if strings.Contains(got[0].text, long) || !strings.Contains(got[0].text, "…") {
		t.Errorf("body not truncated: %q", got[0].text)
	}
	for _, g := range got {
		if strings.Contains(g.text, "already here") {
			t.Errorf("pre-existing message notified: %q", g.text)
		}
	}
}

func TestInboxArrivalBurstNotifiedExactlyOnce(t *testing.T) {
	store, _ := postoffice.Open(t.TempDir())
	fs := &fakeSender{}
	startInboxNotify(t, fs, store)
	for i := 0; i < 5; i++ {
		putInbox(t, store, "step-up", "burst", "b")
	}
	eventually(t, "burst notices", func() bool { return len(fs.texts()) >= 5 })
	time.Sleep(150 * time.Millisecond)
	if n := len(fs.texts()); n != 5 {
		t.Fatalf("want exactly 5 notices, got %d", n)
	}
}

func TestInboxArrivalSkipsOperatorMail(t *testing.T) {
	store, _ := postoffice.Open(t.TempDir())
	fs := &fakeSender{}
	startInboxNotify(t, fs, store)
	putInbox(t, store, "operator", "for the human", "dispatcher handles this")
	putInbox(t, store, "step-up", "agent mail", "b")
	eventually(t, "notice", func() bool { return len(fs.texts()) >= 1 })
	time.Sleep(100 * time.Millisecond)
	got := fs.texts()
	if len(got) != 1 || !strings.Contains(got[0].text, "agent mail") {
		t.Fatalf("got %+v", got)
	}
}

func TestInboxArrivalSendFailureAuditedAndWatcherSurvives(t *testing.T) {
	store, _ := postoffice.Open(t.TempDir())
	fs := &fakeSender{err: errors.New("down")}
	_, buf := startInboxNotify(t, fs, store)
	putInbox(t, store, "step-up", "a", "b")
	eventually(t, "channel_send_error", func() bool { return strings.Contains(buf.String(), "channel_send_error") })
	if !strings.Contains(buf.String(), "inbox_arrival") {
		t.Errorf("audit lacks event: %s", buf.String())
	}
	fs.mu.Lock()
	fs.err = nil
	fs.mu.Unlock()
	putInbox(t, store, "step-up", "c", "d")
	eventually(t, "later notice", func() bool { return len(fs.texts()) >= 2 })
}

func TestInboxArrivalSenderPanicContained(t *testing.T) {
	store, _ := postoffice.Open(t.TempDir())
	fs := &fakeSender{panic: true}
	_, buf := startInboxNotify(t, fs, store)
	putInbox(t, store, "step-up", "a", "b")
	eventually(t, "panic audited", func() bool { return strings.Contains(buf.String(), "channel_send_error") })
}

func TestInboxArrivalNoChannelsIsNoOp(t *testing.T) {
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(&safeBuf{}))
	if err != nil {
		t.Fatal(err)
	}
	d.beginInboxNotify(context.Background()) // must not panic or start anything
}

// fakeBroadcaster is a fakeSender that also implements ChannelBroadcaster.
type fakeBroadcaster struct {
	fakeSender
	broadcasts []topicSend
}

func (f *fakeBroadcaster) Broadcast(_ context.Context, topic, text string) ([]channels.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcasts = append(f.broadcasts, topicSend{topic, text})
	return []channels.SendResult{{Route: channels.Route{Channel: "fake"}, MessageID: "1"}}, nil
}

func (f *fakeBroadcaster) broadcasted() []topicSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]topicSend(nil), f.broadcasts...)
}

func TestInboxArrivalBroadcastsToEveryOpenChannel(t *testing.T) {
	store, _ := postoffice.Open(t.TempDir())
	fb := &fakeBroadcaster{}
	startInboxNotify(t, fb, store)
	putInbox(t, store, "step-up", "need network", "b")
	eventually(t, "broadcast", func() bool { return len(fb.broadcasted()) >= 1 })
	if got := fb.broadcasted()[0]; got.topic != postoffice.Topic || !strings.Contains(got.text, "need network") {
		t.Errorf("broadcast = %+v", got)
	}
	if n := len(fb.texts()); n != 0 {
		t.Errorf("%d SendTopic calls; a broadcaster must be used instead", n)
	}
}
