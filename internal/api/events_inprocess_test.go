package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func stateOf(evs ...Event) func() []Event {
	return func() []Event { return append([]Event(nil), evs...) }
}

// recvEvent takes the next frame from a Stream.
func recvEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("stream closed")
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no frame")
	}
	return Event{}
}

func helloData(t *testing.T, e Event) Hello {
	t.Helper()
	if e.Type != EventHello {
		t.Fatalf("frame %s, want hello", e.Type)
	}
	var h Hello
	if err := json.Unmarshal(e.Data, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

// Subscribe hands an in-process client what GET /events sends: the state
// for no cursor, the missed events for one in the ring, a reset otherwise.
func TestHubSubscribe(t *testing.T) {
	h := NewHub("100", 3)
	h.Publish([]Event{ev(EventTaskUpdated, "p")}, stateOf(ev(EventProjectCreated, "p")))

	full, err := h.Subscribe("")
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	if full.Replay != ReplayFull || full.Cursor != 1 || len(full.Backlog) != 1 ||
		full.Backlog[0].Type != EventProjectCreated || full.Backlog[0].Seq != 1 || full.Backlog[0].Cause != CauseFile {
		t.Errorf("full = %+v", full)
	}
	h.Publish([]Event{ev(EventTaskStatus, "p")}, nil)
	if e := <-full.Events(); e.Seq != 2 || e.Type != EventTaskStatus {
		t.Errorf("live = %+v", e)
	}

	delta, err := h.Subscribe("100.1")
	if err != nil {
		t.Fatal(err)
	}
	if delta.Replay != ReplayDelta || len(delta.Backlog) != 1 || delta.Backlog[0].Seq != 2 {
		t.Errorf("delta = %+v", delta)
	}
	delta.Close()
	delta.Close() // twice is fine
	select {
	case <-delta.Dropped():
	default:
		t.Error("Close did not end the subscription")
	}

	for _, c := range []string{"99.1", "0"} {
		h.Publish([]Event{ev(EventTaskUpdated, "p"), ev(EventTaskUpdated, "p"), ev(EventTaskUpdated, "p")}, nil)
		r, err := h.Subscribe(c)
		if err != nil {
			t.Fatal(err)
		}
		if r.Replay != ReplayReset || len(r.Backlog) != 0 {
			t.Errorf("Subscribe(%q) = %+v, want a reset", c, r)
		}
		r.Close()
	}
	if _, err := h.Subscribe("x"); err == nil {
		t.Error("an unreadable cursor should be an error")
	}
	if cur, evs := h.State(); cur != h.Cursor() || len(evs) != 1 || evs[0].Seq != cur {
		t.Errorf("State = %d %+v", cur, evs)
	}
}

// Stream waits for the first state, then sends hello and the state, then
// the live events but audit; dropped for falling behind, it resumes from
// the ring with a delta hello and no gap.
func TestHubStream(t *testing.T) {
	h := NewHub("100", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := h.Stream(ctx, "")
	select {
	case e := <-ch:
		t.Fatalf("frame %s before the first state", e.Type)
	case <-time.After(50 * time.Millisecond):
	}
	h.Publish(nil, stateOf(ev(EventProjectCreated, "p"), ev(EventTaskCreated, "p")))
	if hl := helloData(t, recvEvent(t, ch)); hl.Replay != ReplayFull || hl.Epoch != "100" || hl.APIVersion != Version {
		t.Errorf("hello = %+v", hl)
	}
	if e := recvEvent(t, ch); e.Type != EventProjectCreated {
		t.Errorf("first = %s", e.Type)
	}
	if e := recvEvent(t, ch); e.Type != EventTaskCreated {
		t.Errorf("second = %s", e.Type)
	}
	waitSubscribers(t, h, 1)
	h.Publish([]Event{ev(EventAudit, "p"), ev(EventTaskStatus, "p")}, nil)
	if e := recvEvent(t, ch); e.Type != EventTaskStatus || e.Seq != 2 {
		t.Errorf("live = %+v, want task.status 2 (audit filtered)", e)
	}

	// Overflow the subscriber's buffer while nobody reads.
	for i := 0; i < subscriberBuffer+10; i++ {
		h.Publish([]Event{ev(EventTaskUpdated, "p")}, nil)
	}
	last := h.Cursor()
	seq := uint64(2)
	sawDelta := false
	for seq < last {
		e := recvEvent(t, ch)
		if e.Type == EventHello {
			if hl := helloData(t, e); hl.Replay != ReplayDelta {
				t.Fatalf("resume hello = %+v", hl)
			}
			sawDelta = true
			continue
		}
		if e.Seq != seq+1 {
			t.Fatalf("seq %d after %d: a gap", e.Seq, seq)
		}
		seq = e.Seq
	}
	if !sawDelta {
		t.Error("the stream was never dropped and resumed")
	}
	cancel()
	for range ch {
	}
}

// A Stream from a cursor the ring no longer holds starts with a reset.
func TestHubStreamReset(t *testing.T) {
	h := NewHub("100", 0)
	h.Publish(nil, stateOf())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := h.Stream(ctx, "99.4")
	if hl := helloData(t, recvEvent(t, ch)); hl.Replay != ReplayReset {
		t.Errorf("hello = %+v", hl)
	}
	if e := recvEvent(t, ch); e.Type != EventReset {
		t.Errorf("after hello: %s", e.Type)
	}
}
