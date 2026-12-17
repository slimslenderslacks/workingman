package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/audit"
)

// staticGateway is a GatewaySource that always hands out url-<gen>, bumping
// gen on Invalidate.
type staticGateway struct {
	mu  sync.Mutex
	gen int
}

func (g *staticGateway) URL(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return fmt.Sprintf("http://gw/%d", g.gen), nil
}

func (g *staticGateway) Invalidate(context.Context, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gen++
}

type echoConn struct {
	id     string
	lost   bool
	calls  int
	closed int
}

func (c *echoConn) ID() string { return c.id }

func (c *echoConn) CallTool(_ context.Context, name string, _ map[string]any) (ToolResult, error) {
	c.calls++
	if c.lost {
		return ToolResult{}, fmt.Errorf("tools/call: %w", ErrSessionLost)
	}
	return ToolResult{Content: []Content{{Type: "text", Text: c.id + ":" + name}}}, nil
}

func (c *echoConn) Close(context.Context) error { c.closed++; return nil }

// TestDaemonSessionToolCaller checks the generic path a non-review consumer
// uses: CallTool through the ToolCaller interface, events and log lines
// named after Name, a lost session recreated and the call retried on it.
func TestDaemonSessionToolCaller(t *testing.T) {
	buf := &safeBuf{}
	var logs []string
	var conns []*echoConn
	m := &DaemonSession{
		Gateway: &staticGateway{},
		Name:    "slack",
		Audit:   audit.New(buf).Log,
		Logf:    func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Open: func(_ context.Context, url string) (SessionConn, error) {
			c := &echoConn{id: fmt.Sprintf("s%d", len(conns)+1)}
			conns = append(conns, c)
			return c, nil
		},
	}
	var tc ToolCaller = m
	res, err := tc.CallTool(context.Background(), "send", nil)
	if err != nil || res.Text() != "s1:send" {
		t.Fatalf("CallTool = %q, %v", res.Text(), err)
	}
	conns[0].lost = true
	res, err = tc.CallTool(context.Background(), "send", nil)
	if err != nil || res.Text() != "s2:send" {
		t.Fatalf("CallTool after loss = %q, %v", res.Text(), err)
	}
	m.Close()
	if conns[1].closed != 1 {
		t.Errorf("session closed %d times, want 1", conns[1].closed)
	}
	out := buf.String()
	for _, ev := range []string{"slack_mcp_session_opened", "slack_mcp_session_lost", "slack_mcp_session_recreated", "slack_mcp_session_closed"} {
		if !strings.Contains(out, ev) {
			t.Errorf("audit missing %s:\n%s", ev, out)
		}
	}
	if len(logs) == 0 || !strings.HasPrefix(logs[0], "slack MCP: ") {
		t.Errorf("log lines = %q, want a \"slack MCP: \" prefix", logs)
	}
	if _, err := tc.CallTool(context.Background(), "send", nil); err == nil {
		t.Error("CallTool succeeded after Close")
	}
}

type listConn struct {
	echoConn
	lists int
}

func (c *listConn) ListTools(context.Context) ([]Tool, error) {
	c.lists++
	if c.lost {
		return nil, fmt.Errorf("tools/list: %w", ErrSessionLost)
	}
	return []Tool{{Name: "x-" + c.id}}, nil
}

// TestDaemonSessionListTools checks tools/list goes through the shared
// session, recreating a lost one, and fails cleanly on a connection that
// cannot list.
func TestDaemonSessionListTools(t *testing.T) {
	var conns []*listConn
	m := &DaemonSession{
		Gateway: &staticGateway{},
		Name:    "slack",
		Logf:    func(string, ...any) {},
		Open: func(context.Context, string) (SessionConn, error) {
			c := &listConn{echoConn: echoConn{id: fmt.Sprintf("s%d", len(conns)+1)}}
			conns = append(conns, c)
			return c, nil
		},
	}
	var l ToolLister = m
	tools, err := l.ListTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "x-s1" {
		t.Fatalf("ListTools = %v, %v", tools, err)
	}
	conns[0].lost = true
	tools, err = l.ListTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "x-s2" {
		t.Fatalf("ListTools after loss = %v, %v", tools, err)
	}

	plain := &DaemonSession{
		Gateway: &staticGateway{},
		Name:    "slack",
		Logf:    func(string, ...any) {},
		Open:    func(context.Context, string) (SessionConn, error) { return &echoConn{id: "p"}, nil },
	}
	if _, err := plain.ListTools(context.Background()); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("ListTools on a non-lister = %v, want not supported", err)
	}
}

// sessionServer is a streamable-HTTP MCP server that hands out a new session
// id per initialize and can forget them, as a gateway that expired or lost
// its sessions does. Every path is a gateway; paths in broken forget each
// session as soon as it makes a tool call.
type sessionServer struct {
	mu      sync.Mutex
	next    int
	live    map[string]bool // session ids the server knows
	broken  map[string]bool // gateway paths
	log     []string        // "<path> <method> <session id>"
	deleted []string
}

func (f *sessionServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.Header.Get("Mcp-Session-Id")
	if r.Method == http.MethodDelete {
		f.deleted = append(f.deleted, id)
		delete(f.live, id)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params map[string]any  `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.log = append(f.log, r.URL.Path+" "+msg.Method+" "+id)
	if msg.Method == "initialize" {
		f.next++
		id = fmt.Sprintf("sess-%d", f.next)
		f.live[id] = true
		w.Header().Set("Mcp-Session-Id", id)
		writeRPC(w, msg.ID, map[string]any{"protocolVersion": ProtocolVersion, "capabilities": map[string]any{}})
		return
	}
	if msg.Method == "tools/call" && f.broken[r.URL.Path] {
		delete(f.live, id)
	}
	if !f.live[id] {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	switch msg.Method {
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		writeRPC(w, msg.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": id + ":" + msg.Params["name"].(string)}}})
	default:
		http.Error(w, "unexpected method "+msg.Method, http.StatusBadRequest)
	}
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// drop forgets a session, as an expired session or a restarted gateway does.
func (f *sessionServer) drop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
}

// count returns how many requests matched "<path> <method>".
func (f *sessionServer) count(path, method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.log {
		if strings.HasPrefix(l, path+" "+method+" ") {
			n++
		}
	}
	return n
}

// serverGateway hands out <base>/gw/<gen> and bumps gen on Invalidate.
type serverGateway struct {
	base        string
	mu          sync.Mutex
	gen         int
	invalidated []string
}

func (g *serverGateway) URL(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return fmt.Sprintf("%s/gw/%d", g.base, g.gen), nil
}

func (g *serverGateway) Invalidate(_ context.Context, url string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.invalidated = append(g.invalidated, url)
	g.gen++
}

func newSessionRig(t *testing.T) (*sessionServer, *serverGateway, *DaemonSession, *safeBuf) {
	t.Helper()
	f := &sessionServer{live: map[string]bool{}, broken: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	gw := &serverGateway{base: srv.URL}
	buf := &safeBuf{}
	m := &DaemonSession{Gateway: gw, Name: "review", Audit: audit.New(buf).Log, Logf: func(string, ...any) {}}
	t.Cleanup(m.Close)
	return f, gw, m, buf
}

// TestDaemonSessionReinitializesDroppedSession: when the server forgets the
// session (404 "session not found"), the real client re-initializes a new
// session (initialize + notifications/initialized), retries the call on it
// and keeps using it.
func TestDaemonSessionReinitializesDroppedSession(t *testing.T) {
	f, gw, m, buf := newSessionRig(t)
	ctx := context.Background()
	var reported []error
	report := func(err error) { reported = append(reported, err) }

	res, err := m.CallToolReporting(ctx, "pull_request_read", nil, report)
	if err != nil || res.Text() != "sess-1:pull_request_read" {
		t.Fatalf("first call = %q, %v", res.Text(), err)
	}
	f.drop("sess-1")
	res, err = m.CallToolReporting(ctx, "pull_request_read", nil, report)
	if err != nil || res.Text() != "sess-2:pull_request_read" {
		t.Fatalf("call after drop = %q, %v\n%s", res.Text(), err, buf.String())
	}
	if len(reported) != 0 {
		t.Errorf("a recovered loss was reported as a tool error: %v", reported)
	}
	if n := f.count("/gw/0", "initialize"); n != 2 {
		t.Errorf("initialize sent %d times, want 2", n)
	}
	if n := f.count("/gw/0", "notifications/initialized"); n != 2 {
		t.Errorf("notifications/initialized sent %d times, want 2", n)
	}
	// Later calls reuse the new session.
	res, err = m.CallToolReporting(ctx, "pull_request_read", nil, report)
	if err != nil || res.Text() != "sess-2:pull_request_read" {
		t.Fatalf("third call = %q, %v", res.Text(), err)
	}
	if n := f.count("/gw/0", "initialize"); n != 2 {
		t.Errorf("initialize sent %d times after reuse, want 2", n)
	}
	if len(gw.invalidated) != 0 {
		t.Errorf("gateway invalidated on a single loss: %v", gw.invalidated)
	}
	out := buf.String()
	for _, want := range []string{"review_mcp_session_lost", "session not found", "review_mcp_session_recreated", "session=sess-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("audit missing %q:\n%s", want, out)
		}
	}
}

// TestDaemonSessionSecondLossSurfaces: a gateway that forgets even the
// freshly initialized session fails the call (one retry, no loop) with
// ErrSessionLost, and is invalidated so the next call opens on a new
// gateway and succeeds.
func TestDaemonSessionSecondLossSurfaces(t *testing.T) {
	f, gw, m, buf := newSessionRig(t)
	ctx := context.Background()
	f.mu.Lock()
	f.broken["/gw/0"] = true
	f.mu.Unlock()
	var reported []error
	_, err := m.CallToolReporting(ctx, "pull_request_read", nil, func(err error) { reported = append(reported, err) })
	if !errors.Is(err, ErrSessionLost) {
		t.Fatalf("err = %v, want ErrSessionLost", err)
	}
	if len(reported) != 1 || reported[0] != err {
		t.Errorf("reported = %v, want the final error once", reported)
	}
	if n := f.count("/gw/0", "tools/call"); n != 2 {
		t.Errorf("tools/call sent %d times, want 2 (one retry)", n)
	}
	if n := f.count("/gw/0", "initialize"); n != 2 {
		t.Errorf("initialize sent %d times, want 2", n)
	}
	if len(gw.invalidated) != 1 || !strings.HasSuffix(gw.invalidated[0], "/gw/0") {
		t.Errorf("invalidated = %v, want [/gw/0]", gw.invalidated)
	}
	if !strings.Contains(buf.String(), "review_mcp_gateway_gone") {
		t.Errorf("audit missing review_mcp_gateway_gone:\n%s", buf.String())
	}

	res, err := m.CallTool(ctx, "pull_request_read", nil)
	if err != nil || res.Text() != "sess-3:pull_request_read" {
		t.Fatalf("call on the new gateway = %q, %v\n%s", res.Text(), err, buf.String())
	}
	if n := f.count("/gw/1", "initialize"); n != 1 {
		t.Errorf("initialize on the new gateway sent %d times, want 1", n)
	}
}
