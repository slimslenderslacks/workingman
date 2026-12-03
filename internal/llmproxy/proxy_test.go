package llmproxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/capsule"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// sseFrames is an Anthropic stream: text, then a tool_use with split
// input_json_delta, then message_delta and (optionally) message_stop.
func sseFrames(model, text string, stop bool) []string {
	half := len(text) / 2
	f := []string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","model":"` + model + `","usage":{"input_tokens":10,"cache_creation_input_tokens":5,"cache_read_input_tokens":100,"output_tokens":1}}}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: ping` + "\n" + `data: {"type":"ping"}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + jsonOf(text[:half]) + `}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + jsonOf(text[half:]) + `}}`,
		`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_9","name":"Bash","input":{}}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\": \"ls"}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":" -la\"}"}}`,
		`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":1}`,
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`,
	}
	if stop {
		f = append(f, `event: message_stop`+"\n"+`data: {"type":"message_stop"}`)
	}
	for i := range f {
		f[i] += "\n\n"
	}
	return f
}

func sseStream(model, text string, stop bool) string {
	return strings.Join(sseFrames(model, text, stop), "")
}

// recPub records published events.
type recPub struct {
	mu  sync.Mutex
	evs []capsule.Event
	ch  chan struct{}
}

func newRecPub() *recPub { return &recPub{ch: make(chan struct{}, 1024)} }

func (p *recPub) Publish(ev capsule.Event) bool {
	p.mu.Lock()
	p.evs = append(p.evs, ev)
	p.mu.Unlock()
	p.ch <- struct{}{}
	return true
}

// wait returns the first n events, failing after 5 s.
func (p *recPub) wait(t *testing.T, n int) []capsule.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		p.mu.Lock()
		if len(p.evs) >= n {
			out := append([]capsule.Event(nil), p.evs...)
			p.mu.Unlock()
			return out
		}
		p.mu.Unlock()
		select {
		case <-p.ch:
		case <-deadline:
			t.Fatalf("timed out waiting for %d events", n)
		}
	}
}

func (p *recPub) pair(t *testing.T) (*capsule.PreEvent, *capsule.PostEvent) {
	t.Helper()
	evs := p.wait(t, 2)
	if evs[0].Kind != capsule.KindPre || evs[1].Kind != capsule.KindPost || evs[0].RequestID != evs[1].RequestID || evs[0].SessionID != evs[1].SessionID {
		t.Fatalf("events %+v", evs)
	}
	return evs[0].Body.(*capsule.PreEvent), evs[1].Body.(*capsule.PostEvent)
}

type upstreamReq struct {
	Path, Auth, XAPIKey, ProxyAuth, Session, XFF string
	Body                                         []byte
}

// testUpstream records requests and runs handle.
type testUpstream struct {
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []upstreamReq
	handle http.HandlerFunc
}

func newUpstream(t *testing.T, h http.HandlerFunc) *testUpstream {
	t.Helper()
	u := &testUpstream{handle: h}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, upstreamReq{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), XAPIKey: r.Header.Get("X-Api-Key"), ProxyAuth: r.Header.Get("Proxy-Authorization"), Session: r.Header.Get(SessionHeader), XFF: r.Header.Get("X-Forwarded-For"), Body: body})
		h := u.handle
		u.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *testUpstream) requests() []upstreamReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamReq(nil), u.reqs...)
}

type fixedResolver Identity

func (f fixedResolver) Resolve(string) Identity { return Identity(f) }

// newProxy starts a proxy in front of up, publishing to pub (nil: forward
// only). It returns the sandbox base URL.
func newProxy(t *testing.T, up *testUpstream, pub EventPublisher, mod func(*Config)) (*Server, string) {
	t.Helper()
	cfg := Config{
		Upstream:       up.srv.URL,
		Key:            testKey,
		Credential:     func(context.Context) (string, error) { return "gateway-secret", nil },
		Publisher:      pub,
		UserEmail:      "jim@example.com",
		GatewayName:    "workingman@test",
		HealthInterval: -1,
		Transport:      up.srv.Client().Transport,
		Resolver:       fixedResolver{Session: "orch-1", Kind: "task", Project: "ws", Task: "t1"},
	}
	if pub == nil {
		cfg.Publisher = nil
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Serve(l)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s, "http://" + l.Addr().String() + "/s/acp-sb1/" + TokenFor(testKey, "acp-sb1")
}

const reqBody = `{"model":"claude-opus-5-5","stream":true,"max_tokens":100,"system":"sys","messages":[{"role":"user","content":"hi there"}]}`

func post(t *testing.T, url, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sandbox-placeholder")
	req.Header.Set("X-Api-Key", "sandbox-placeholder")
	req.Header.Set("Proxy-Authorization", "Basic xyz")
	req.Header.Set(SessionHeader, "claude-sess-1")
	req.Header.Set("User-Agent", "claude-cli/9.9 (external, sdk-ts)")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func streamHandler(frames []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			w.(http.Flusher).Flush()
		}
	}
}

func TestStreamingForwardsAndPublishes(t *testing.T) {
	stream := sseStream("claude-opus-5-5-20261101", "Hello there, friend", true)
	up := newUpstream(t, streamHandler(sseFrames("claude-opus-5-5-20261101", "Hello there, friend", true)))
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)

	resp := post(t, base+"/v1/messages?beta=true", reqBody, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != stream {
		t.Fatalf("status %d, body differs:\n%s", resp.StatusCode, got)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}

	r := up.requests()[0]
	if r.Path != "/v1/messages" || string(r.Body) != reqBody {
		t.Fatalf("upstream got %s %q", r.Path, r.Body)
	}
	if r.Auth != "Bearer gateway-secret" || r.XAPIKey != "" || r.ProxyAuth != "" {
		t.Fatalf("upstream auth %+v", r)
	}
	if r.Session != "claude-sess-1" || r.XFF != "" {
		t.Fatalf("headers %+v", r)
	}

	pre, postEv := pub.pair(t)
	if pre.Model != "claude-opus-5-5" || pre.SessionID != "claude-sess-1" || pre.User != "jim@example.com" {
		t.Fatalf("pre %s", jsonOf(pre))
	}
	if jsonOf(pre.Messages) != `[{"role":"system","content":"sys"},{"role":"user","content":"hi there"}]` {
		t.Fatalf("messages %s", jsonOf(pre.Messages))
	}
	if c := pre.Caller; c.KeyAlias != "workingman" || c.EndUserID != "acp-sb1" || c.UserAgent != "claude-cli/9.9 (external, sdk-ts)" || c.ProjectAlias != "ws" || c.UserEmail != "jim@example.com" {
		t.Fatalf("caller %+v", c)
	}
	h := pre.Request.Headers
	if pre.Request.GatewayName != "workingman@test" || h["x-workingman-sandbox"] != "acp-sb1" || h["x-workingman-session"] != "orch-1" || h["x-workingman-kind"] != "task" || h["x-workingman-task"] != "t1" || h["x-workingman-project"] != "ws" {
		t.Fatalf("request %+v", pre.Request)
	}
	if !postEv.Success || postEv.Answer != "Hello there, friend" || postEv.PromptTokens != 115 || postEv.CompletionTokens != 42 || postEv.TotalTokens != 157 {
		t.Fatalf("post %s", jsonOf(postEv))
	}
	if postEv.Provider != "anthropic" || postEv.ProviderModel != "claude-opus-5-5-20261101" || postEv.Model != "claude-opus-5-5" {
		t.Fatalf("post %s", jsonOf(postEv))
	}
	// Nothing credential-shaped reaches Capsule.
	all := jsonOf(pre) + jsonOf(postEv)
	for _, bad := range []string{"gateway-secret", "sandbox-placeholder", "Basic xyz"} {
		if strings.Contains(all, bad) {
			t.Fatalf("%q leaked into events", bad)
		}
	}
}

// lockstepHandler sends one frame, then waits until the test says the
// client has it before sending the next: if anything between buffered a
// frame, the stream deadlocks and the test times out.
func lockstepHandler(frames []string, ack <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			w.(http.Flusher).Flush()
			select {
			case <-ack:
			case <-time.After(3 * time.Second):
				return // the client never saw this frame: buffered
			case <-r.Context().Done():
				return
			}
		}
	}
}

// readLockstep reads the frames one at a time, acking each, and returns
// how long the slowest frame took to arrive.
func readLockstep(t *testing.T, resp *http.Response, frames []string, ack chan<- struct{}) time.Duration {
	t.Helper()
	br := bufio.NewReader(resp.Body)
	var slowest time.Duration
	for i, f := range frames {
		start := time.Now()
		buf := make([]byte, len(f))
		if _, err := io.ReadFull(br, buf); err != nil {
			t.Fatalf("frame %d: %v (buffered?)", i, err)
		}
		if string(buf) != f {
			t.Fatalf("frame %d = %q, want %q", i, buf, f)
		}
		if d := time.Since(start); d > slowest {
			slowest = d
		}
		ack <- struct{}{}
	}
	return slowest
}

func TestStreamingNoBuffering(t *testing.T) {
	frames := sseFrames("m", "abcdefgh", true)
	ack := make(chan struct{})
	up := newUpstream(t, lockstepHandler(frames, ack))
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", reqBody, nil)
	defer resp.Body.Close()
	readLockstep(t, resp, frames, ack)
	_, postEv := pub.pair(t)
	if !postEv.Success || postEv.Answer != "abcdefgh" {
		t.Fatalf("post %s", jsonOf(postEv))
	}
}

// TestCapsuleOutageNeverChangesLLMResponse runs the same lock-step stream
// with Capsule healthy, hanging (never answers), failing (503) and
// unreachable, and checks the bytes the agent sees are identical and
// arrive frame by frame each time.
func TestCapsuleOutageNeverChangesLLMResponse(t *testing.T) {
	frames := sseFrames("m", "the same answer every time", true)
	hang := make(chan struct{})
	defer close(hang)
	modes := map[string]http.HandlerFunc{
		"healthy": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"decision":"deny","reason":"r"}`)
		},
		"hanging": func(w http.ResponseWriter, r *http.Request) {
			// Read the body so net/http notices when the client gives up.
			_, _ = io.ReadAll(r.Body)
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		},
		"failing": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
	}
	run := func(t *testing.T, endpoint string) {
		client, err := capsule.NewClient(capsule.ClientConfig{Endpoint: endpoint, Token: "jwt", Timeout: 30 * time.Second, RetryDelay: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		pub := capsule.NewPublisher(capsule.PublisherConfig{Sender: client, Workers: 1, Queue: 4})
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_ = pub.Close(ctx)
		}()
		ack := make(chan struct{})
		up := newUpstream(t, lockstepHandler(frames, ack))
		_, base := newProxy(t, up, pub, nil)
		for i := range 3 {
			start := time.Now()
			resp := post(t, base+"/v1/messages", reqBody, nil)
			slowest := readLockstep(t, resp, frames, ack)
			rest, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if len(rest) != 0 || resp.StatusCode != 200 {
				t.Fatalf("call %d: status %d, trailing %q", i, resp.StatusCode, rest)
			}
			if slowest > time.Second || time.Since(start) > 3*time.Second {
				t.Fatalf("call %d slowed down: slowest frame %v", i, slowest)
			}
		}
	}
	for name, h := range modes {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			run(t, srv.URL)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		run(t, url)
	})
}

const jsonResp = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5-x","content":[{"type":"text","text":"Plain "},{"type":"text","text":"answer"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a"}}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`

func TestJSONResponse(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, jsonResp)
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"q"}]}`, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != jsonResp {
		t.Fatalf("body %s", got)
	}
	_, p := pub.pair(t)
	if !p.Success || p.Answer != "Plain answer" || p.PromptTokens != 7 || p.CompletionTokens != 3 || p.ProviderModel != "claude-haiku-5-5-x" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestGzipResponse(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, jsonResp)
	_ = zw.Close()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz.Bytes())
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	// Ask for gzip explicitly so the client does not decode it: the bytes
	// must pass through untouched.
	resp := post(t, base+"/v1/messages", `{"model":"m","messages":[]}`, map[string]string{"Accept-Encoding": "gzip"})
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, gz.Bytes()) || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("gzip body changed")
	}
	_, p := pub.pair(t)
	if !p.Success || p.Answer != "Plain answer" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestUnknownEncodingIsMetadataOnly(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "\x00\x01opaque")
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", `{"model":"m","messages":[]}`, map[string]string{"Accept-Encoding": "br"})
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	_, p := pub.pair(t)
	if p.Answer != "" || p.Model != "m" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestUpstreamErrorsPassThrough(t *testing.T) {
	for _, tc := range []struct {
		status          int
		body, retry     string
		wantCode, wantM string
	}{
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, "7", "rate_limit_error", "slow down"},
		{529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, "", "overloaded_error", "Overloaded"},
		{500, `oops`, "", "http_500", ""},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.retry != "" {
					w.Header().Set("Retry-After", tc.retry)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			pub := newRecPub()
			_, base := newProxy(t, up, pub, nil)
			resp := post(t, base+"/v1/messages", reqBody, nil)
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status || string(got) != tc.body || resp.Header.Get("Retry-After") != tc.retry {
				t.Fatalf("status %d body %q retry %q", resp.StatusCode, got, resp.Header.Get("Retry-After"))
			}
			_, p := pub.pair(t)
			if p.Success || p.ErrorCode != tc.wantCode || p.ErrorMessage != tc.wantM {
				t.Fatalf("post %s", jsonOf(p))
			}
		})
	}
}

func TestStreamErrorEvent(t *testing.T) {
	frames := sseFrames("m", "partial", false)[:4]
	frames = append(frames, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	up := newUpstream(t, streamHandler(frames))
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", reqBody, nil)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	_, p := pub.pair(t)
	if p.Success || p.ErrorCode != "overloaded_error" || p.Answer != "" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestUpstreamResetMidStream(t *testing.T) {
	frames := sseFrames("m", "partial answer", false)[:5]
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			w.(http.Flusher).Flush()
		}
		// Kill the connection without finishing the chunked body.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", reqBody, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(got), strings.Join(frames, "")) {
		t.Fatalf("client did not get the frames sent before the reset: %q", got)
	}
	_, p := pub.pair(t)
	if p.Success || p.ErrorCode != "upstream_reset" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestUpstreamUnreachable502(t *testing.T) {
	up := newUpstream(t, func(http.ResponseWriter, *http.Request) {})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, func(c *Config) {
		c.Upstream = "http://127.0.0.1:1"
		c.Transport = nil
	})
	resp := post(t, base+"/v1/messages", reqBody, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var env struct {
		Type  string
		Error struct{ Type, Message string }
	}
	_ = json.Unmarshal(got, &env)
	if resp.StatusCode != 502 || env.Type != "error" || env.Error.Type != "api_error" || !strings.Contains(env.Error.Message, "workingman llm-proxy: upstream 127.0.0.1:1") {
		t.Fatalf("status %d body %s", resp.StatusCode, got)
	}
	_, p := pub.pair(t)
	if p.Success || p.ErrorCode != "api_error" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestClientCancel(t *testing.T) {
	frames := sseFrames("m", "never finished", true)
	cancelled := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frames[0])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", strings.NewReader(reqBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(frames[0]))
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("client cancel did not cancel the upstream request")
	}
	_, p := pub.pair(t)
	if p.Success || p.ErrorCode != "client_cancelled" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestTokenRejected(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { t.Error("upstream called") })
	pub := newRecPub()
	s, base := newProxy(t, up, pub, nil)
	root := base[:strings.Index(base, "/s/")]
	for _, path := range []string{
		"/v1/messages",
		"/s/acp-sb1/wrongtokenwrongtoken00/v1/messages",
		"/s/acp-sb2/" + TokenFor(testKey, "acp-sb1") + "/v1/messages", // another sandbox's token
		"/s/acp-sb1/",
		"/s/acp-sb1/" + TokenFor(testKey, "acp-sb1")[:10] + "/healthz",
	} {
		resp := post(t, root+path, reqBody, nil)
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 403 || !strings.Contains(string(got), `"permission_error"`) {
			t.Fatalf("%s: status %d body %s", path, resp.StatusCode, got)
		}
	}
	if s.Stats().TokenRejected != 5 || len(up.requests()) != 0 {
		t.Fatalf("stats %+v", s.Stats())
	}
	pub.mu.Lock()
	defer pub.mu.Unlock()
	if len(pub.evs) != 0 {
		t.Fatal("rejected calls published events")
	}
}

func TestXAPIKeyAndPassthrough(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") })
	_, base := newProxy(t, up, nil, func(c *Config) { c.AuthHeader = AuthXAPIKey })
	resp := post(t, base+"/v1/messages/count_tokens", reqBody, nil)
	resp.Body.Close()
	r := up.requests()[0]
	if r.XAPIKey != "gateway-secret" || r.Auth != "" || r.ProxyAuth != "" || r.Path != "/v1/messages/count_tokens" {
		t.Fatalf("x-api-key mode: %+v", r)
	}

	up2 := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") })
	_, base2 := newProxy(t, up2, nil, func(c *Config) { c.Passthrough = true; c.Credential = nil })
	resp = post(t, base2+"/v1/models", "", nil)
	resp.Body.Close()
	r = up2.requests()[0]
	if r.Auth != "Bearer sandbox-placeholder" || r.XAPIKey != "sandbox-placeholder" || r.ProxyAuth != "" {
		t.Fatalf("passthrough: %+v", r)
	}
}

func TestOnlyMessagesPublish(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"input_tokens":3}`) })
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	for _, p := range []string{"/v1/messages/count_tokens", "/v1/models", "/v1/chat/completions"} {
		resp := post(t, base+p, reqBody, nil)
		resp.Body.Close()
	}
	resp := post(t, base+"/v1/messages", reqBody, nil)
	resp.Body.Close()
	evs := pub.wait(t, 2)
	time.Sleep(50 * time.Millisecond)
	pub.mu.Lock()
	n := len(pub.evs)
	pub.mu.Unlock()
	if n != 2 || evs[0].Kind != capsule.KindPre {
		t.Fatalf("%d events", n)
	}
}

func TestHealthz(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health/readiness" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(500)
			return
		}
		_, _ = io.WriteString(w, `{"status":"healthy"}`)
	})
	s, base := newProxy(t, up, nil, nil)
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || strings.TrimSpace(string(got)) != `{"ok":true,"upstream":"ok"}` {
		t.Fatalf("healthz %d %s", resp.StatusCode, got)
	}
	if len(up.requests()) != 0 {
		t.Fatal("healthz forwarded")
	}
	if err := s.CheckUpstream(context.Background()); err != nil || s.Stats().UpstreamStatus != UpstreamOK {
		t.Fatalf("CheckUpstream %v %+v", err, s.Stats())
	}
	up.mu.Lock()
	up.handle = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }
	up.mu.Unlock()
	if err := s.CheckUpstream(context.Background()); err == nil {
		t.Fatal("503 readiness reported healthy")
	}
	resp, _ = http.Get(base + "/healthz")
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(got), `"degraded"`) {
		t.Fatalf("healthz after failure: %s", got)
	}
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

func TestUpstreamTLSErrorAudited(t *testing.T) {
	tlsUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsUp.Close()
	a := &recAudit{}
	s, err := New(context.Background(), Config{
		Upstream: tlsUp.URL, Key: testKey, HealthInterval: -1, Audit: a,
		Credential: func(context.Context) (string, error) { return "c", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckUpstream(context.Background()); err == nil {
		t.Fatal("untrusted cert accepted")
	}
	if len(a.lines) != 1 || !strings.HasPrefix(a.lines[0], "llm_proxy_upstream_tls error") || !strings.Contains(a.lines[0], "--extra-ca-certs") {
		t.Fatalf("audit %q", a.lines)
	}
	// With the test server's CA as the extra bundle, it is trusted.
	pemCA := pemOf(tlsUp.Certificate().Raw)
	s2, err := New(context.Background(), Config{
		Upstream: tlsUp.URL, Key: testKey, HealthInterval: -1, ExtraCAPEM: pemCA,
		Credential: func(context.Context) (string, error) { return "c", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.CheckUpstream(context.Background()); err != nil || s2.Stats().UpstreamStatus != UpstreamOK {
		t.Fatalf("with extra CA: %v", err)
	}
}

func TestCredentialReloadOn401(t *testing.T) {
	var n atomic.Int32
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer v2" {
			w.WriteHeader(401)
			return
		}
		_, _ = io.WriteString(w, "{}")
	})
	_, base := newProxy(t, up, nil, func(c *Config) {
		c.Credential = func(context.Context) (string, error) {
			if n.Add(1) == 1 {
				return "v1", nil
			}
			return "v2", nil
		}
	})
	resp := post(t, base+"/v1/models", "", nil)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for n.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	resp = post(t, base+"/v1/models", "", nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("after reload: %d", resp.StatusCode)
	}
	// Another 401 within the minute does not reload again.
	up.mu.Lock()
	up.handle = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }
	up.mu.Unlock()
	resp = post(t, base+"/v1/models", "", nil)
	resp.Body.Close()
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 2 {
		t.Fatalf("%d loads", n.Load())
	}
}

func TestRequestCaptureCap(t *testing.T) {
	up := newUpstream(t, streamHandler(sseFrames("m", "ok", true)))
	pub := newRecPub()
	s, base := newProxy(t, up, pub, func(c *Config) { c.CaptureMax = 1024 })
	big := `{"model":"claude-big","messages":[{"role":"user","content":"` + strings.Repeat("x", 8192) + `"}]}`
	resp := post(t, base+"/v1/messages", big, nil)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if r := up.requests()[0]; string(r.Body) != big {
		t.Fatal("upstream did not get the whole body")
	}
	pre, p := pub.pair(t)
	if pre.Model != "claude-big" || len(pre.Messages) != 0 {
		t.Fatalf("pre over cap should be metadata only: %s", jsonOf(pre))
	}
	if !p.Success {
		t.Fatalf("post %s", jsonOf(p))
	}
	if s.Stats().CaptureTruncated == 0 {
		t.Fatal("truncation not counted")
	}
	if used := s.captureUsed.Load(); used != 0 {
		t.Fatalf("capture budget leaked: %d", used)
	}
}

func TestGlobalCaptureBudget(t *testing.T) {
	up := newUpstream(t, streamHandler(sseFrames("m", "ok", true)))
	pub := newRecPub()
	s, base := newProxy(t, up, pub, func(c *Config) { c.CaptureBudget = 100 })
	resp := post(t, base+"/v1/messages", reqBody, nil)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	pre, _ := pub.pair(t)
	if len(pre.Messages) != 0 || pre.Model != "claude-opus-5-5" {
		t.Fatalf("pre %s", jsonOf(pre))
	}
	waitUntil(t, func() bool { return s.captureUsed.Load() == 0 })
}

func TestResponseCaptureCapKeepsForwarding(t *testing.T) {
	text := strings.Repeat("y", 4096)
	frames := sseFrames("m", text, true)
	up := newUpstream(t, streamHandler(frames))
	pub := newRecPub()
	s, base := newProxy(t, up, pub, func(c *Config) { c.CaptureMax = 4096 }) // response cap 1 KiB
	resp := post(t, base+"/v1/messages", `{"model":"m","messages":[]}`, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != strings.Join(frames, "") {
		t.Fatal("client stream changed by the capture cap")
	}
	_, p := pub.pair(t)
	if p.Answer == text {
		t.Fatalf("answer should be cut short at the cap")
	}
	if s.Stats().CaptureTruncated == 0 {
		t.Fatal("not counted")
	}
	waitUntil(t, func() bool { return s.captureUsed.Load() == 0 })
}

// blockingPub blocks every Publish until released, standing in for a
// parser that falls far behind.
type blockingPub struct {
	release chan struct{}
	inner   *recPub
}

func (b *blockingPub) Publish(ev capsule.Event) bool {
	<-b.release
	return b.inner.Publish(ev)
}

func TestParserBackpressureNeverBlocksForwarding(t *testing.T) {
	// 40 frames, each flushed after a pause so each is its own read, against
	// a parser channel of 4 while the observer goroutine is stuck publishing
	// pre: chunks pile up, capture stops, and the stream still reaches the
	// client in full.
	var frames []string
	frames = append(frames, sseFrames("m", "", false)[:2]...)
	for i := range 40 {
		frames = append(frames, fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"%d \"}}\n\n", i))
	}
	frames = append(frames, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
	})
	bp := &blockingPub{release: make(chan struct{}), inner: newRecPub()}
	s, base := newProxy(t, up, bp, nil)
	s.respChunks = 4
	done := make(chan []byte)
	go func() {
		resp := post(t, base+"/v1/messages", reqBody, nil)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- b
	}()
	select {
	case got := <-done:
		if string(got) != strings.Join(frames, "") {
			t.Fatal("stream changed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forwarding waited on the parser")
	}
	close(bp.release)
	_, p := bp.inner.pair(t)
	if s.Stats().CaptureTruncated == 0 || !p.Success {
		t.Fatalf("backpressure: stats %+v post %s", s.Stats(), jsonOf(p))
	}
	waitUntil(t, func() bool { return s.captureUsed.Load() == 0 })
}

func TestRedactionInEvents(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","model":"m","content":[{"type":"text","text":"your key is sk-ant-abcdefghijklmnopqrstuvwx"}],"usage":{}}`)
	})
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	body := `{"model":"m","messages":[{"role":"user","content":"AWS_SECRET_ACCESS_KEY=abcd1234efgh5678"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"Bash","input":{"command":"curl -H 'Authorization: Bearer abcdefghijklmnopqrst' x"}}]}]}`
	resp := post(t, base+"/v1/messages", body, nil)
	resp.Body.Close()
	pre, p := pub.pair(t)
	all := jsonOf(pre) + jsonOf(p)
	for _, leak := range []string{"abcd1234efgh5678", "abcdefghijklmnopqrst", "sk-ant-abcdefghijklmnopqrstuvwx"} {
		if strings.Contains(all, leak) {
			t.Fatalf("%q not redacted: %s", leak, all)
		}
	}
	if !strings.Contains(all, "AWS_SECRET_ACCESS_KEY") || !strings.Contains(all, "[REDACTED]") {
		t.Fatalf("surrounding text lost: %s", all)
	}
}

func TestMetadataMode(t *testing.T) {
	up := newUpstream(t, streamHandler(sseFrames("m", "secret answer", true)))
	pub := newRecPub()
	_, base := newProxy(t, up, pub, func(c *Config) { c.Content = ContentMetadata })
	resp := post(t, base+"/v1/messages", reqBody, nil)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	pre, p := pub.pair(t)
	if jsonOf(pre.Messages) != `[{"role":"system","content":""},{"role":"user","content":""}]` || p.Answer != "" || p.CompletionTokens != 42 {
		t.Fatalf("pre %s post %s", jsonOf(pre), jsonOf(p))
	}
}

func TestSessionFallbacks(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") })
	pub := newRecPub()
	_, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", `{"model":"m","metadata":{"user_id":"u__session_abc"},"messages":[]}`, map[string]string{SessionHeader: ""})
	resp.Body.Close()
	resp = post(t, base+"/v1/messages", `{"model":"m","messages":[]}`, map[string]string{SessionHeader: ""})
	resp.Body.Close()
	evs := pub.wait(t, 4)
	sessions := map[string]bool{}
	for _, ev := range evs {
		sessions[ev.SessionID] = true
	}
	if !sessions["abc"] || !sessions["wm:acp-sb1"] {
		t.Fatalf("sessions %v", sessions)
	}
}

func TestNewValidates(t *testing.T) {
	ok := func(context.Context) (string, error) { return "c", nil }
	for name, cfg := range map[string]Config{
		"no key":        {Credential: ok},
		"no credential": {Key: testKey},
		"public listen": {Key: testKey, Credential: ok, Listen: "0.0.0.0:7079"},
		"bad upstream":  {Key: testKey, Credential: ok, Upstream: "ftp://x"},
		"bad extra ca":  {Key: testKey, Credential: ok, ExtraCAPEM: []byte("junk")},
	} {
		if _, err := New(context.Background(), cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := New(context.Background(), Config{Key: testKey, Credential: func(context.Context) (string, error) { return "", fmt.Errorf("op down") }}); err == nil {
		t.Error("credential error ignored")
	}
}

func TestShutdownDrainsInFlight(t *testing.T) {
	release := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fs := sseFrames("m", "drained", true)
		_, _ = io.WriteString(w, fs[0])
		w.(http.Flusher).Flush()
		<-release
		for _, f := range fs[1:] {
			_, _ = io.WriteString(w, f)
		}
	})
	pub := newRecPub()
	s, base := newProxy(t, up, pub, nil)
	resp := post(t, base+"/v1/messages", reqBody, nil)
	buf := make([]byte, 10)
	_, _ = io.ReadFull(resp.Body, buf)
	shut := make(chan error)
	go func() { shut <- s.Shutdown(context.Background()) }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	_, p := pub.pair(t)
	if !p.Success || p.Answer != "drained" {
		t.Fatalf("post %s", jsonOf(p))
	}
}

func TestAuditStarted(t *testing.T) {
	up := newUpstream(t, func(http.ResponseWriter, *http.Request) {})
	a := &recAudit{}
	newProxy(t, up, nil, func(c *Config) {
		c.Audit = a
		c.CredentialRef = "op://v/LLM gateway/credential"
		c.CapsuleEndpointHost = "agents.capsule.security"
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.lines) != 1 || !strings.HasPrefix(a.lines[0], "llm_proxy_started listen 127.0.0.1:") || !strings.Contains(a.lines[0], "credential_ref op://v/LLM gateway/credential") || strings.Contains(a.lines[0], "gateway-secret") {
		t.Fatalf("audit %q", a.lines)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func pemOf(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
