package capsule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCapsule is a stand-in for the hooks API. It records every request
// and answers with handle (default: 200 {"decision":"allow"}).
type fakeCapsule struct {
	mu     sync.Mutex
	reqs   []fakeReq
	handle func(w http.ResponseWriter, r fakeReq, n int) // n: 1-based count of requests so far
	srv    *httptest.Server
}

type fakeReq struct {
	Path, Auth, Correlation, ContentType string
	Body                                 map[string]any
}

func newFakeCapsule(t *testing.T) *fakeCapsule {
	t.Helper()
	f := &fakeCapsule{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		fr := fakeReq{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Correlation: r.Header.Get("X-Correlation-Id"), ContentType: r.Header.Get("Content-Type")}
		_ = json.Unmarshal(data, &fr.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, fr)
		n := len(f.reqs)
		h := f.handle
		f.mu.Unlock()
		if h != nil {
			h(w, fr, n)
			return
		}
		_, _ = io.WriteString(w, `{"decision":"allow"}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCapsule) requests() []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReq(nil), f.reqs...)
}

func (f *fakeCapsule) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{Endpoint: f.srv.URL, Token: "jwt-token", RetryDelay: 10 * time.Millisecond, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func preEv(id, sess string) Event {
	return Event{Kind: KindPre, RequestID: id, SessionID: sess, Sandbox: "sb", Body: &PreEvent{RequestID: id, Model: "m", SessionID: sess, Messages: []Message{{Role: "user", Content: "hi"}}}}
}

func postEv(id, sess string) Event {
	return Event{Kind: KindPost, RequestID: id, SessionID: sess, Sandbox: "sb", Body: &PostEvent{RequestID: id, Model: "m", SessionID: sess, Success: true}}
}

func TestNewClient(t *testing.T) {
	if _, err := NewClient(ClientConfig{}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("empty endpoint: %v, want ErrDisabled", err)
	}
	if _, err := NewClient(ClientConfig{Endpoint: "https://x"}); err == nil {
		t.Fatal("missing token accepted")
	}
	if _, err := NewClient(ClientConfig{Endpoint: "ftp://x", Token: "t"}); err == nil {
		t.Fatal("ftp endpoint accepted")
	}
	for in, want := range map[string]string{
		"https://agents.capsule.security":                   "https://agents.capsule.security/v1/litellm/hooks",
		"https://agents.capsule.security/":                  "https://agents.capsule.security/v1/litellm/hooks",
		"https://agents.capsule.security/v1/litellm/hooks":  "https://agents.capsule.security/v1/litellm/hooks",
		"https://agents.capsule.security/v1/litellm/hooks/": "https://agents.capsule.security/v1/litellm/hooks",
	} {
		c, err := NewClient(ClientConfig{Endpoint: in, Token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if c.BaseURL() != want {
			t.Errorf("%s → %s, want %s", in, c.BaseURL(), want)
		}
	}
}

func TestClientSendHeadersAndVerdict(t *testing.T) {
	f := newFakeCapsule(t)
	f.handle = func(w http.ResponseWriter, r fakeReq, n int) {
		_, _ = io.WriteString(w, `{"decision":"deny","reason":"exfil","triggeredPolicyIds":["p1"]}`)
	}
	c := f.client(t)
	v, err := c.Send(context.Background(), preEv("req-1", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if !v.Deny() || v.DenyReason() != "exfil" || len(v.TriggeredPolicyIDs) != 1 {
		t.Fatalf("verdict %+v", v)
	}
	r := f.requests()[0]
	if r.Path != "/v1/litellm/hooks/events/pre" || r.Auth != "Bearer jwt-token" || r.Correlation != "req-1" || r.ContentType != "application/json" {
		t.Fatalf("request %+v", r)
	}
	if r.Body["requestId"] != "req-1" || r.Body["sessionId"] != "s1" || r.Body["model"] != "m" {
		t.Fatalf("body %v", r.Body)
	}
	if _, ok := r.Body["caller"]; ok {
		t.Fatal("empty caller should be omitted")
	}

	if _, err := c.Send(context.Background(), postEv("req-1", "s1")); err != nil {
		t.Fatal(err)
	}
	if p := f.requests()[1].Path; p != "/v1/litellm/hooks/events/post" {
		t.Fatalf("post path %s", p)
	}
}

func TestVerdictDefaults(t *testing.T) {
	if (Verdict{Decision: "allow"}).Deny() || (Verdict{}).Deny() {
		t.Fatal("non-deny treated as deny")
	}
	if (Verdict{Decision: "deny"}).DenyReason() != "policy violation" {
		t.Fatal("default reason")
	}
}

func TestClientRetriesOnceOn5xxAnd429(t *testing.T) {
	for _, code := range []int{500, 503, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newFakeCapsule(t)
			f.handle = func(w http.ResponseWriter, r fakeReq, n int) { w.WriteHeader(code) }
			_, err := f.client(t).Send(context.Background(), preEv("r", "s"))
			var se *StatusError
			if !errors.As(err, &se) || se.Code != code {
				t.Fatalf("err %v", err)
			}
			reqs := f.requests()
			if len(reqs) != 2 {
				t.Fatalf("%d attempts, want 2 (one retry)", len(reqs))
			}
			if reqs[0].Correlation != "r" || reqs[1].Correlation != "r" || reqs[1].Body["requestId"] != "r" {
				t.Fatal("retry must reuse requestId and X-Correlation-Id")
			}
		})
	}
}

func TestClientRetrySucceeds(t *testing.T) {
	f := newFakeCapsule(t)
	f.handle = func(w http.ResponseWriter, r fakeReq, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(502)
			return
		}
		_, _ = io.WriteString(w, `{"decision":"allow"}`)
	}
	if _, err := f.client(t).Send(context.Background(), preEv("r", "s")); err != nil {
		t.Fatal(err)
	}
	if n := len(f.requests()); n != 2 {
		t.Fatalf("%d attempts", n)
	}
}

func TestClient4xxNotRetriedAndLoggedOncePerMinute(t *testing.T) {
	f := newFakeCapsule(t)
	f.handle = func(w http.ResponseWriter, r fakeReq, n int) {
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"message":["property stream should not exist"],"token":"sk-abcdefghijklmnopqrstu"}`)
	}
	var logs []string
	now := time.Unix(1000, 0)
	c, _ := NewClient(ClientConfig{Endpoint: f.srv.URL, Token: "t", Logf: func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }, now: func() time.Time { return now }})
	for range 3 {
		if _, err := c.Send(context.Background(), preEv("r", "s")); err == nil {
			t.Fatal("422 not reported")
		}
	}
	if n := len(f.requests()); n != 3 {
		t.Fatalf("%d attempts for 3 sends, want 3 (no retry)", n)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "should not exist") || strings.Contains(logs[0], "sk-abcdef") {
		t.Fatalf("logs %q", logs)
	}
	now = now.Add(61 * time.Second)
	_, _ = c.Send(context.Background(), preEv("r", "s"))
	if len(logs) != 2 {
		t.Fatalf("not logged again after a minute: %q", logs)
	}
}

func TestClientNetworkErrorRetried(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, _ := NewClient(ClientConfig{Endpoint: url, Token: "t", RetryDelay: time.Millisecond})
	_, err := c.Send(context.Background(), preEv("r", "s"))
	if err == nil || !Retryable(err) {
		t.Fatalf("err %v", err)
	}
}

func TestSafeHeaderName(t *testing.T) {
	for _, n := range []string{"Authorization", "x-api-key", "Cookie", "x-auth-token", "x-secret", "password"} {
		if SafeHeaderName(n) {
			t.Errorf("%s allowed", n)
		}
	}
	for _, n := range []string{"x-workingman-sandbox", "x-workingman-task", "user-agent"} {
		if !SafeHeaderName(n) {
			t.Errorf("%s refused", n)
		}
	}
}

// --- Publisher ---

// recSender records the order events were sent in and fails or blocks on
// demand.
type recSender struct {
	mu    sync.Mutex
	sent  []Event
	fail  func(ev Event) error
	block chan struct{} // when set, Send waits on it
	deny  bool
}

func (s *recSender) Send(ctx context.Context, ev Event) (Verdict, error) {
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return Verdict{}, ctx.Err()
		}
	}
	s.mu.Lock()
	s.sent = append(s.sent, ev)
	s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(ev); err != nil {
			return Verdict{}, err
		}
	}
	if s.deny && ev.Kind == KindPre {
		return Verdict{Decision: "deny", Reason: "nope"}, nil
	}
	return Verdict{Decision: "allow"}, nil
}

func (s *recSender) events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event(nil), s.sent...)
}

type recAudit struct {
	mu    sync.Mutex
	lines []string
}

func (a *recAudit) Log(event string, kv ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lines = append(a.lines, event+" "+strings.Join(kv, " "))
}

func (a *recAudit) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.lines...)
}

func closeP(t *testing.T, p *Publisher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPublisherOrderPerSession(t *testing.T) {
	s := &recSender{}
	p := NewPublisher(PublisherConfig{Sender: s, Workers: 4, Queue: 4096})
	for i := range 200 {
		sess := fmt.Sprintf("s%d", i%7)
		id := fmt.Sprintf("r%d", i)
		p.Publish(preEv(id, sess))
		p.Publish(postEv(id, sess))
	}
	closeP(t, p)
	evs := s.events()
	if len(evs) != 400 {
		t.Fatalf("sent %d, want 400", len(evs))
	}
	last := map[string]int{}
	seenPre := map[string]bool{}
	for _, ev := range evs {
		var n int
		fmt.Sscanf(ev.RequestID, "r%d", &n)
		if prev, ok := last[ev.SessionID]; ok && n < prev {
			t.Fatalf("session %s out of order: %d after %d", ev.SessionID, n, prev)
		}
		last[ev.SessionID] = n
		if ev.Kind == KindPre {
			seenPre[ev.RequestID] = true
		} else if !seenPre[ev.RequestID] {
			t.Fatalf("post %s before its pre", ev.RequestID)
		}
	}
	if st := p.Stats(); st.Sent != 400 || st.Failed != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestPublisherNeverBlocksAndDropsPairs(t *testing.T) {
	s := &recSender{block: make(chan struct{})}
	p := NewPublisher(PublisherConfig{Sender: s, Workers: 1, Queue: 2})
	start := time.Now()
	// The worker takes the first and blocks in Send; two more fill the
	// queue; the rest are dropped.
	p.Publish(preEv("a", "s"))
	waitFor(t, func() bool { return p.Stats().QueueDepth == 0 })
	p.Publish(preEv("b", "s"))
	p.Publish(preEv("c", "s"))
	if p.Publish(preEv("d", "s")) {
		t.Fatal("full queue accepted an event")
	}
	if time.Since(start) > time.Second {
		t.Fatal("Publish blocked")
	}
	// d's post must be dropped too, even once there is room.
	close(s.block)
	waitFor(t, func() bool { return p.Stats().QueueDepth == 0 })
	if p.Publish(postEv("d", "s")) {
		t.Fatal("post of a dropped pre was queued")
	}
	p.Publish(postEv("b", "s"))
	closeP(t, p)
	st := p.Stats()
	if st.Dropped[DropQueueFull] != 1 || st.Dropped[DropPairDropped] != 1 {
		t.Fatalf("dropped %v", st.Dropped)
	}
	for _, ev := range s.events() {
		if ev.RequestID == "d" {
			t.Fatal("d reached Capsule")
		}
	}
}

func TestPublisherFailedPreDropsPost(t *testing.T) {
	s := &recSender{fail: func(ev Event) error {
		if ev.RequestID == "x" {
			return &StatusError{Code: 400}
		}
		return nil
	}}
	p := NewPublisher(PublisherConfig{Sender: s, Workers: 1})
	p.Publish(preEv("x", "s"))
	waitFor(t, func() bool { return p.Stats().Failed == 1 })
	p.Publish(postEv("x", "s"))
	closeP(t, p)
	if n := len(s.events()); n != 1 {
		t.Fatalf("sent %d events, want only the failed pre", n)
	}
	if p.Stats().Dropped[DropPairDropped] != 1 {
		t.Fatalf("stats %+v", p.Stats())
	}
}

func TestPublisherDenyAuditedNotEnforced(t *testing.T) {
	s := &recSender{deny: true}
	a := &recAudit{}
	var denies atomic.Int32
	p := NewPublisher(PublisherConfig{Sender: s, Audit: a, OnDeny: func(Event, Verdict) { denies.Add(1) }})
	if !p.Publish(preEv("r1", "sess")) {
		t.Fatal("not queued")
	}
	p.Publish(postEv("r1", "sess"))
	closeP(t, p)
	if len(s.events()) != 2 {
		t.Fatal("post after a deny must still be sent (observe-only)")
	}
	lines := a.all()
	if len(lines) != 1 || lines[0] != "capsule_llm_deny sandbox sb session sess request_id r1 reason nope" {
		t.Fatalf("audit %q", lines)
	}
	if p.Stats().Denied != 1 || denies.Load() != 1 {
		t.Fatalf("stats %+v", p.Stats())
	}
}

func TestPublisherBreaker(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	s := &recSender{fail: func(Event) error {
		if down.Load() {
			return errors.New("connection refused")
		}
		return nil
	}}
	a := &recAudit{}
	var mu sync.Mutex
	now := time.Unix(0, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	p := NewPublisher(PublisherConfig{Sender: s, Workers: 1, Audit: a, BreakerFails: 3, BreakerPause: 30 * time.Second, now: clock})
	for i := range 3 {
		p.Publish(postEv(fmt.Sprint(i), "s"))
	}
	waitFor(t, func() bool { return p.Stats().BreakerOpen })
	if p.Publish(postEv("dropped", "s")) {
		t.Fatal("open breaker accepted an event")
	}
	if p.Stats().Dropped[DropBreakerOpen] != 1 {
		t.Fatalf("stats %+v", p.Stats())
	}
	// Past the pause, one probe goes; it fails, so the breaker reopens
	// without a second audit line.
	mu.Lock()
	now = now.Add(31 * time.Second)
	mu.Unlock()
	p.Publish(postEv("probe1", "s"))
	waitFor(t, func() bool { return p.Stats().Failed == 4 })
	if !p.Stats().BreakerOpen || p.Publish(postEv("x", "s")) {
		t.Fatal("failed probe should reopen the breaker")
	}
	// Capsule recovers; the next probe closes it.
	down.Store(false)
	mu.Lock()
	now = now.Add(31 * time.Second)
	mu.Unlock()
	p.Publish(postEv("probe2", "s"))
	waitFor(t, func() bool { return !p.Stats().BreakerOpen })
	if !p.Publish(postEv("after", "s")) {
		t.Fatal("closed breaker refused an event")
	}
	closeP(t, p)
	n := 0
	for _, l := range a.all() {
		if strings.HasPrefix(l, "capsule_unavailable") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("capsule_unavailable written %d times, want once per open: %q", n, a.all())
	}
}

func TestPublisherCloseDrainsThenDrops(t *testing.T) {
	s := &recSender{block: make(chan struct{})}
	p := NewPublisher(PublisherConfig{Sender: s, Workers: 1, Queue: 10})
	for i := range 5 {
		p.Publish(postEv(fmt.Sprint(i), "s"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close: %v", err)
	}
	st := p.Stats()
	if st.Dropped[DropShutdown] != 4 || st.Failed != 1 {
		t.Fatalf("stats %+v", st)
	}
	if p.Publish(postEv("late", "s")) || p.Stats().Dropped[DropClosed] != 1 {
		t.Fatal("publish after close")
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal("second Close:", err)
	}
}

func TestPublisherAgainstFakeCapsuleOutage(t *testing.T) {
	f := newFakeCapsule(t)
	var down atomic.Bool
	down.Store(true)
	f.handle = func(w http.ResponseWriter, r fakeReq, n int) {
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, `{"decision":"allow"}`)
	}
	p := NewPublisher(PublisherConfig{Sender: f.client(t), Workers: 2})
	p.Publish(preEv("a", "s"))
	p.Publish(postEv("a", "s"))
	waitFor(t, func() bool { st := p.Stats(); return st.Failed == 1 && st.Dropped[DropPairDropped] == 1 })
	down.Store(false)
	p.Publish(preEv("b", "s"))
	p.Publish(postEv("b", "s"))
	closeP(t, p)
	var paths []string
	for _, r := range f.requests() {
		paths = append(paths, r.Correlation+r.Path[len(HooksPath):])
	}
	want := "a/events/pre a/events/pre b/events/pre b/events/post"
	if got := strings.Join(paths, " "); got != want {
		t.Fatalf("requests %q, want %q", got, want)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
