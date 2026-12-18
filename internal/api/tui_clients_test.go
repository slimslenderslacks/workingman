package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTUISource is a Source with a TUI registry that remembers its calls.
type fakeTUISource struct {
	fakeSource
	mu      sync.Mutex
	clients map[string]TUITerminal
	calls   []string
	lease   int
}

func (f *fakeTUISource) RegisterTUI(_ context.Context, w WriteRequest, req TUIRegistration) (WriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "register "+req.ID+" "+req.Terminal.Name)
	f.clients[req.ID] = req.Terminal
	return WriteResult{Body: TUILease{ID: req.ID, Terminal: req.Terminal.Name, LeaseSeconds: f.lease}}, nil
}

func (f *fakeTUISource) RenewTUI(_ context.Context, w WriteRequest, id string) (WriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "renew "+id)
	t, ok := f.clients[id]
	if !ok {
		return WriteResult{}, fmt.Errorf("%w: no TUI client %q", ErrNotFound, id)
	}
	return WriteResult{Body: TUILease{ID: id, Terminal: t.Name, LeaseSeconds: f.lease}}, nil
}

func (f *fakeTUISource) UnregisterTUI(_ context.Context, w WriteRequest, id string) (WriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "unregister "+id)
	_, ok := f.clients[id]
	delete(f.clients, id)
	return WriteResult{Noop: !ok, Body: map[string]any{"id": id}}, nil
}

// forget drops id as an expired lease would.
func (f *fakeTUISource) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.clients, id)
}

func (f *fakeTUISource) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newFakeTUISource() *fakeTUISource {
	return &fakeTUISource{clients: map[string]TUITerminal{}, lease: 45}
}

func sendJSON(t *testing.T, h http.Handler, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "localhost"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTUIClientEndpoints(t *testing.T) {
	src := newFakeTUISource()
	s, tok := newTestServer(t, src)
	var logged []string
	s.Log = func(event string, kv ...string) { logged = append(logged, event+" "+strings.Join(kv, " ")) }
	h := s.Handler("")
	p := Prefix + "/tui-clients"

	rec := sendJSON(t, h, "POST", p, tok, `{"id":"tui-1","terminal":{"name":"kitty","env":{"KITTY_LISTEN_ON":"unix:/tmp/k"}}}`)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"terminal": "kitty"`) {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	if got := src.clients["tui-1"]; got.Name != "kitty" || got.Env["KITTY_LISTEN_ON"] != "unix:/tmp/k" {
		t.Errorf("registered %+v", got)
	}
	if rec := sendJSON(t, h, "POST", p+"/tui-1/heartbeat", tok, ""); rec.Code != http.StatusOK {
		t.Errorf("heartbeat: %d %s", rec.Code, rec.Body)
	}
	if rec := sendJSON(t, h, "POST", p+"/tui-2/heartbeat", tok, ""); rec.Code != http.StatusNotFound {
		t.Errorf("heartbeat of an unknown id: %d %s", rec.Code, rec.Body)
	}
	if rec := sendJSON(t, h, "DELETE", p+"/tui-1", tok, ""); rec.Code != http.StatusAccepted {
		t.Errorf("unregister: %d %s", rec.Code, rec.Body)
	}
	if rec := sendJSON(t, h, "DELETE", p+"/tui-1", tok, ""); rec.Code != http.StatusOK {
		t.Errorf("unregister again: %d %s, want a 200 no-op", rec.Code, rec.Body)
	}
	// Register and unregister are audited; heartbeats, and a heartbeat's
	// routine 404, are not.
	var writes []string
	for _, l := range logged {
		if strings.HasPrefix(l, "api_write") {
			writes = append(writes, l)
		}
	}
	if len(writes) != 3 || !strings.Contains(writes[0], "action tui_register") || !strings.Contains(writes[1], "action tui_unregister") || !strings.Contains(writes[2], "noop true") {
		t.Errorf("audit lines = %q", writes)
	}

	for name, tc := range map[string]struct{ method, path, body string }{
		"no id":            {"POST", p, `{"terminal":{"name":"kitty"}}`},
		"bad id":           {"POST", p, `{"id":"a/b","terminal":{"name":"kitty"}}`},
		"long id":          {"POST", p, `{"id":"` + strings.Repeat("a", MaxTUIClientID+1) + `","terminal":{"name":"kitty"}}`},
		"unknown field":    {"POST", p, `{"id":"x","terminal":{"name":"kitty"},"pid":1}`},
		"big env value":    {"POST", p, `{"id":"x","terminal":{"name":"kitty","env":{"KITTY_PID":"` + strings.Repeat("1", maxTUIEnvValue+1) + `"}}}`},
		"bad heartbeat id": {"POST", p + "/a.b%20c/heartbeat", ""},
		"heartbeat body":   {"POST", p + "/x/heartbeat", `{"terminal":{}}`},
	} {
		if rec := sendJSON(t, h, tc.method, tc.path, tok, tc.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
	if rec := sendJSON(t, h, "POST", p, "", `{"id":"x","terminal":{"name":"kitty"}}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := sendJSON(t, h, "POST", p+"/x/heartbeat", "wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("heartbeat with a wrong token: %d", rec.Code)
	}
	req := httptest.NewRequest("POST", p, strings.NewReader(`{"id":"x","terminal":{"name":"kitty"}}`))
	req.Host = "localhost"
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain body: %d", rec.Code)
	}
	if rec := sendJSON(t, h, "GET", p, tok, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
}

func TestTUIClientEndpointsWithoutRegistry(t *testing.T) {
	s, tok := newTestServer(t, &fakeSource{})
	h := s.Handler("")
	if rec := sendJSON(t, h, "POST", Prefix+"/tui-clients", tok, `{"id":"x","terminal":{"name":"kitty"}}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("register: %d", rec.Code)
	}
	if rec := sendJSON(t, h, "POST", Prefix+"/tui-clients/x/heartbeat", tok, ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("heartbeat: %d", rec.Code)
	}
}

func TestClientAttachTUI(t *testing.T) {
	src := newFakeTUISource()
	src.lease = 3 // renew every second
	s, tok := newTestServer(t, src)
	ts := httptest.NewServer(s.Handler(""))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	c := &Client{Addr: "localhost:" + u.Port(), Token: tok}

	id := NewTUIClientID()
	if !ValidTUIClientID(id) {
		t.Fatalf("NewTUIClientID() = %q, not a valid id", id)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.AttachTUI(ctx, id, TUITerminal{Name: "ghostty"}, func(err error) { t.Errorf("onErr: %v", err) })
	}()

	waitFor := func(what string, ok func([]string) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok(src.callList()) {
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %s; calls = %q", what, src.callList())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	count := func(calls []string, prefix string) int {
		n := 0
		for _, c := range calls {
			if strings.HasPrefix(c, prefix) {
				n++
			}
		}
		return n
	}
	waitFor("a renewal", func(c []string) bool { return count(c, "renew "+id) >= 1 })
	// The lease is lost (a daemon restart): the next beat registers again.
	src.forget(id)
	waitFor("a second registration", func(c []string) bool { return count(c, "register "+id+" ghostty") >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("AttachTUI: %v", err)
	}
	if calls := src.callList(); calls[len(calls)-1] != "unregister "+id {
		t.Errorf("calls = %q, want a final unregister", calls)
	}
}

func TestClientAttachTUIRefused(t *testing.T) {
	s, tok := newTestServer(t, &fakeSource{})
	ts := httptest.NewServer(s.Handler(""))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	c := &Client{Addr: "localhost:" + u.Port(), Token: tok}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.AttachTUI(ctx, "x", TUITerminal{Name: "kitty"}, nil)
	if !statusIs(err, http.StatusServiceUnavailable) {
		t.Errorf("AttachTUI with no registry = %v, want the 503", err)
	}
	c.Token = "wrong"
	if err := c.AttachTUI(ctx, "x", TUITerminal{Name: "kitty"}, nil); !statusIs(err, http.StatusUnauthorized) {
		t.Errorf("AttachTUI with a wrong token = %v, want the 401", err)
	}
}
