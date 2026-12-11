package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// End-to-end session prompt delivery: the real primer and the real session
// prompter, both attaching with acpchat, against e2eAgent (acp-wrapper's
// bridge and a scripted ACP agent in one) on a real agent.sock, with the
// senders going through the real post-office MCP server.

// e2ePrompt is a session/prompt the fake agent received.
type e2ePrompt struct {
	SessionID string
	Text      string
	Sender    string
	Injected  bool
}

// e2eAgent stands in for acp-wrapper's agent.sock bridge and the sandboxed
// ACP agent behind it. Like the hub it fans every agent frame out to every
// client and into stream.log, and records each client's session/prompt in
// stream.log (acpclient.PromptRecordLine) before the agent sees it. Like a
// one-shot wrapper (--exit-when-empty) it ends the session, marking
// session.json exited, once a client has connected and the last one leaves.
// onPrompt scripts the n-th prompt (1-based) on its own goroutine.
type e2eAgent struct {
	t     *testing.T
	store session.Store
	id    string
	ln    net.Listener
	log   *os.File

	mu       sync.Mutex
	clients  map[net.Conn]struct{}
	ever     bool
	exited   bool
	methods  []string
	prompts  []e2ePrompt
	onPrompt func(n int, reqID json.RawMessage, sessionID string)
}

func newE2EAgent(t *testing.T, store session.Store, id string) *e2eAgent {
	t.Helper()
	if err := os.MkdirAll(store.Dir(id), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &e2eAgent{t: t, store: store, id: id, clients: map[net.Conn]struct{}{}}
	a.onPrompt = func(_ int, reqID json.RawMessage, sid string) {
		a.chunk(sid, "done")
		a.answer(reqID, "end_turn")
	}
	var err error
	if a.log, err = os.OpenFile(a.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
		t.Fatal(err)
	}
	if a.ln, err = net.Listen("unix", store.SocketPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(session.Session{
		ID: id, Kind: agent.TaskAgent.String(), Status: session.StatusRunning,
		SocketPath: store.SocketPath(id), LogPath: a.logPath(), SandboxName: "acp-" + id,
		CreatedAt: time.Now(), Workspaces: []string{"/ws"},
	}); err != nil {
		t.Fatal(err)
	}
	go a.accept()
	t.Cleanup(a.stop)
	return a
}

func (a *e2eAgent) logPath() string { return filepath.Join(a.store.Dir(a.id), "stream.log") }

func (a *e2eAgent) accept() {
	for {
		conn, err := a.ln.Accept()
		if err != nil {
			return
		}
		a.mu.Lock()
		if a.exited {
			a.mu.Unlock()
			conn.Close()
			continue
		}
		a.clients[conn] = struct{}{}
		a.ever = true
		a.mu.Unlock()
		go a.serve(conn)
	}
}

func (a *e2eAgent) serve(conn net.Conn) {
	br := bufio.NewReader(conn)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			a.handle(line)
		}
		if err != nil {
			break
		}
	}
	conn.Close()
	a.mu.Lock()
	delete(a.clients, conn)
	last := a.ever && len(a.clients) == 0 && !a.exited
	a.mu.Unlock()
	if last {
		a.exit()
	}
}

// exit ends the session as the wrapper does when its agent exits.
func (a *e2eAgent) exit() {
	a.mu.Lock()
	a.exited = true
	a.mu.Unlock()
	a.ln.Close()
	rec, err := a.store.Read(a.id)
	if err != nil {
		a.t.Error(err)
		return
	}
	rec.Status = session.StatusExited
	if err := a.store.Write(rec); err != nil {
		a.t.Error(err)
	}
}

func (a *e2eAgent) handle(line []byte) {
	if rec := acpclient.PromptRecordLine(line); rec != nil {
		a.mu.Lock()
		_, _ = a.log.Write(rec)
		a.mu.Unlock()
	}
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
			Meta map[string]any `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &f) != nil || f.Method == "" {
		return // a client's answer to an agent request
	}
	a.mu.Lock()
	a.methods = append(a.methods, f.Method)
	a.mu.Unlock()
	switch f.Method {
	case "initialize":
		a.result(f.ID, map[string]any{"protocolVersion": 1})
	case "session/new":
		a.result(f.ID, map[string]any{"sessionId": "acp-" + a.id})
	case "session/prompt":
		p := e2ePrompt{SessionID: f.Params.SessionID}
		if len(f.Params.Prompt) > 0 {
			p.Text = f.Params.Prompt[0].Text
		}
		p.Sender, _ = f.Params.Meta[acpclient.MetaSender].(string)
		p.Injected, _ = f.Params.Meta[acpclient.MetaInjected].(bool)
		a.mu.Lock()
		a.prompts = append(a.prompts, p)
		n, script := len(a.prompts), a.onPrompt
		a.mu.Unlock()
		go script(n, f.ID, p.SessionID)
	case "session/cancel":
	default:
		if len(f.ID) > 0 {
			a.result(f.ID, map[string]any{})
		}
	}
}

// send broadcasts one agent frame to every client and appends it to
// stream.log.
func (a *e2eAgent) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		a.t.Error(err)
		return
	}
	data = append(data, '\n')
	a.mu.Lock()
	defer a.mu.Unlock()
	_, _ = a.log.Write(data)
	for c := range a.clients {
		_, _ = c.Write(data)
	}
}

func (a *e2eAgent) result(id json.RawMessage, v any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": v})
}

func (a *e2eAgent) answer(id json.RawMessage, stop string) {
	a.result(id, map[string]any{"stopReason": stop})
}

func (a *e2eAgent) fail(id json.RawMessage, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": msg}})
}

func (a *e2eAgent) chunk(sid, text string) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": sid,
		"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}},
	}})
}

func (a *e2eAgent) stop() {
	a.ln.Close()
	a.mu.Lock()
	a.exited = true // the test is over: no exit-when-empty
	for c := range a.clients {
		c.Close()
	}
	a.mu.Unlock()
}

func (a *e2eAgent) seen() (methods []string, prompts []e2ePrompt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.methods...), append([]e2ePrompt(nil), a.prompts...)
}

func (a *e2eAgent) promptsN() int { _, p := a.seen(); return len(p) }

func (a *e2eAgent) count(method string) int {
	methods, _ := a.seen()
	n := 0
	for _, m := range methods {
		if m == method {
			n++
		}
	}
	return n
}

func (a *e2eAgent) hasExited() bool {
	rec, err := a.store.Read(a.id)
	return err == nil && rec.Status == session.StatusExited
}

// e2eEnv is a daemon with priming and session prompt delivery running for
// real (no attach seams) over a short sessions root, plus a post-office MCP
// server on the daemon's post-office directory.
type e2eEnv struct {
	d        *Daemon
	buf      *safeBuf
	sessions session.Store
	po       *postoffice.Store
	gateways mcpgateway.Store
	poURL    string
}

const e2eToken = "e2e-token"

func newE2EEnv(t *testing.T) *e2eEnv {
	t.Helper()
	dir := apiTestDir(t) // agent.sock paths must fit in sun_path
	root := filepath.Join(dir, "s")
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf),
		WithRunner(&runner.Runner{AcpLauncher: stubLauncher{}, SessionsRoot: root}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	po, err := postoffice.Open(filepath.Join(t.TempDir(), "post-office"))
	if err != nil {
		t.Fatal(err)
	}
	e := &e2eEnv{
		d: d, buf: buf, sessions: session.Store{Root: root}, po: po,
		gateways: mcpgateway.Store{Dir: filepath.Join(t.TempDir(), "gateways")},
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	d.primePoll = 5 * time.Millisecond
	d.primeDiscover = 50 * time.Millisecond
	d.sessionPrompts.dir = po.Root
	d.sessionPrompts.poll = 10 * time.Millisecond

	srv, err := mcpserver.New(mcpserver.Config{
		Store:      po,
		Resolver:   &mcpserver.Resolver{Gateways: e.gateways, Sessions: e.sessions},
		MaxWait:    3 * time.Second,
		Heartbeat:  100 * time.Millisecond,
		OutboxPoll: 20 * time.Millisecond,
		ExpiryTick: 50 * time.Millisecond,
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	bg := make(chan struct{})
	go func() { defer close(bg); srv.Run(ctx) }()
	hs := httptest.NewServer(mcpserver.RequireBearer(e2eToken, srv.Handler()))
	e.poURL = hs.URL
	t.Cleanup(func() {
		hs.Close()
		cancel()
		<-bg
		d.endHandlers()
	})
	d.beginSessionPrompts(ctx)
	return e
}

// track makes the daemon track the session id as a task agent, which starts
// the primer on it.
func (e *e2eEnv) track(t *testing.T, id string) {
	t.Helper()
	s := newStubSession(id)
	t.Cleanup(func() { s.Close() })
	key := filepath.Join(t.TempDir(), "agent-session-prompt", "project.yaml")
	if !e.d.trackSession(key, s, agent.TaskAgent, strings.TrimPrefix(id, "task-"), nil) {
		t.Fatal("trackSession returned false")
	}
}

func (e *e2eEnv) snapshotOf(t *testing.T, id string) SessionSnapshot {
	t.Helper()
	for _, s := range e.d.Snapshot().Sessions {
		if s.ACP != nil && s.ACP.SessionID == id {
			return s
		}
	}
	t.Fatalf("session %s not in the snapshot", id)
	return SessionSnapshot{}
}

// message returns msg, open or finalized.
func (e *e2eEnv) message(t *testing.T, msg string) postoffice.Message {
	t.Helper()
	if m, err := e.po.Get(msg); err == nil {
		return m
	}
	d, ok, err := e.po.Done(msg)
	if err != nil || !ok {
		t.Fatalf("message %s: not open, not done (%v)", msg, err)
	}
	return d.Message
}

// resolution waits for msg's resolution: claimed, or already finalized by
// post-office.
func (e *e2eEnv) resolution(t *testing.T, msg string) postoffice.Resolution {
	t.Helper()
	var r postoffice.Resolution
	waitUntil(t, "resolution of "+msg, func() bool {
		if c, ok, _ := e.po.Claimed(msg); ok {
			r = c
			return true
		}
		if d, ok, _ := e.po.Done(msg); ok {
			r = d.Resolution
			return true
		}
		return false
	})
	return r
}

func (e *e2eEnv) auditLine(want ...string) (string, bool) {
	for _, l := range strings.Split(e.buf.String(), "\n") {
		if containsAll(l, want...) {
			return l, true
		}
	}
	return "", false
}

func (e *e2eEnv) waitAudit(t *testing.T, want ...string) string {
	t.Helper()
	var line string
	waitUntil(t, "audit "+strings.Join(want, " "), func() bool {
		var ok bool
		line, ok = e.auditLine(want...)
		return ok
	})
	return line
}

// e2eCaller is an agent talking to post-office through its sub-gateway.
type e2eCaller struct {
	t  *testing.T
	cs *mcp.ClientSession
}

type e2eHeaders struct{ gatewayID string }

func (h e2eHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+e2eToken)
	r.Header.Set(mcpserver.GatewayIDHeader, h.gatewayID)
	return http.DefaultTransport.RoundTrip(r)
}

// caller registers sandbox's gateway and a live session of kind for it, and
// connects to post-office as that agent.
func (e *e2eEnv) caller(t *testing.T, sandbox string, kind agent.Kind) *e2eCaller {
	t.Helper()
	gw := "gw-" + sandbox
	if err := e.gateways.Save(mcpgateway.Record{Sandbox: sandbox, ID: gw, Servers: []string{mcpserver.ServerName}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := e.sessions.Write(session.Session{
		ID: kind.String() + "-" + sandbox, SandboxName: sandbox, Kind: kind.String(),
		Status: session.StatusRunning, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	cl := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, nil)
	cs, err := cl.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: e.poURL, HTTPClient: &http.Client{Transport: e2eHeaders{gw}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &e2eCaller{t: t, cs: cs}
}

// call runs a post-office tool and returns its text.
func (c *e2eCaller) call(name string, args map[string]any) string {
	c.t.Helper()
	res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		c.t.Fatalf("%s: %v", name, err)
	}
	var parts []string
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// prompt sends text to session:<target> with prompt_session and returns the
// request id.
func (c *e2eCaller) prompt(target, text string) string {
	c.t.Helper()
	out := c.call("prompt_session", map[string]any{"session_id": target, "text": text, "wait_seconds": 0})
	if st := e2eField(out, "status"); st != "pending" {
		c.t.Fatalf("prompt_session to %s: %s", target, out)
	}
	return e2eField(out, "request_id")
}

// outcome waits for the request's answer as its sender sees it.
func (c *e2eCaller) outcome(id string) string {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := c.call("wait_for_response", map[string]any{"request_id": id, "timeout_seconds": 1})
		if e2eField(out, "status") != "pending" {
			return out
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("request %s still pending: %s", id, out)
		}
	}
}

// e2eField returns a "key: value" line's value from a result text.
func e2eField(text, key string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if v, ok := strings.CutPrefix(line, key+": "); ok {
			return v
		}
	}
	return ""
}

// injectedRecords returns stream.log's records of injected prompts.
func injectedRecords(t *testing.T, path string) []acpclient.PromptRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []acpclient.PromptRecord
	for line := range strings.SplitSeq(string(raw), "\n") {
		if rec, ok := acpclient.ParsePromptRecord([]byte(line)); ok && rec.Injected {
			out = append(out, rec)
		}
	}
	return out
}

// TestSessionPromptE2EResumesStalledSession is the motivating case: the
// opening turn fails with "Authentication required"; the session is held
// open and shown stalled; the wolf's "please continue" runs as a new turn on
// the same ACP session; the stall clears, the wolf sees "delivered", and once
// everyone has left the one-shot session ends, after which a prompt to it is
// rejected.
func TestSessionPromptE2EResumesStalledSession(t *testing.T) {
	e := newE2EEnv(t)
	const id = "task-build-gdoc-sync-tool"
	a := newE2EAgent(t, e.sessions, id)
	a.onPrompt = func(n int, reqID json.RawMessage, sid string) {
		if n == 1 {
			a.fail(reqID, "Authentication required")
			return
		}
		a.chunk(sid, "resuming the work")
		a.answer(reqID, "end_turn")
	}
	e.track(t, id)

	// The opening prompt fails; the primer holds the session, stalled.
	e.waitAudit(t, "session_prime_turn_error", "session="+id, "Authentication required")
	e.waitAudit(t, "session_stalled", "session="+id, "reason=auth")
	if snap := e.snapshotOf(t, id); !snap.Stalled || snap.StalledReason != stallReasonAuth || !strings.Contains(snap.StalledError, "Authentication required") {
		t.Fatalf("snapshot = stalled %v reason %q err %q, want stalled for auth", snap.Stalled, snap.StalledReason, snap.StalledError)
	}
	time.Sleep(50 * time.Millisecond)
	if a.hasExited() {
		t.Fatal("the stalled session ended: the primer let go of it")
	}

	// The wolf asks it to continue.
	wolf := e.caller(t, "wm-p-wolf", agent.WolfAgent)
	msg := wolf.prompt(id, "please continue")
	if out := wolf.outcome(msg); e2eField(out, "status") != "delivered" {
		t.Fatalf("wolf sees:\n%s\nwant status: delivered", out)
	}
	m := e.message(t, msg)
	if r := e.resolution(t, msg); r.Outcome != postoffice.OutcomeDelivered || r.Responder == nil || r.Responder.Kind != postoffice.ResponderDaemon {
		t.Fatalf("resolution = %+v, want delivered by the daemon", r)
	}

	// The agent got it as a new turn on the existing ACP session.
	waitUntil(t, "the injected prompt", func() bool { return a.promptsN() >= 2 })
	_, prompts := a.seen()
	acpID := "acp-" + id
	if p := prompts[0]; p.SessionID != acpID || p.Injected {
		t.Errorf("opening prompt = %+v", p)
	}
	if p := prompts[1]; p.SessionID != acpID || p.Text != "please continue" || !p.Injected || p.Sender != m.From.Display() {
		t.Errorf("injected prompt = %+v, want %q on %s from %q", p, "please continue", acpID, m.From.Display())
	}
	if n := a.count("session/new"); n != 1 {
		t.Errorf("session/new sent %d times, want once (by the primer)", n)
	}

	// Audit, stream.log, prompt_count.
	line := e.waitAudit(t, "session_prompt_injected", "target="+id, "msg="+msg)
	if !strings.Contains(line, "sender="+quoteIfAuditNeeds(m.From.Display())) || strings.Contains(line, "please continue") {
		t.Errorf("audit line %q: want the sender and no body", line)
	}
	waitUntil(t, "the injected prompt in stream.log", func() bool { return len(injectedRecords(t, a.logPath())) == 1 })
	if rec := injectedRecords(t, a.logPath())[0]; rec.Text != "please continue" || rec.Sender != m.From.Display() {
		t.Errorf("stream.log record = %+v", rec)
	}

	// The stall clears once the resume turn ends normally.
	e.waitAudit(t, "session_unstalled", "session="+id, "why=resumed")
	waitUntil(t, "the stall to clear", func() bool { _, stalled := e.d.SessionStalled(id); return !stalled })
	if snap := e.snapshotOf(t, id); snap.Stalled {
		t.Error("snapshot still shows the session stalled")
	}
	if rec, err := e.sessions.Read(id); err != nil || rec.PromptCount != 2 {
		t.Errorf("prompt_count = %d (%v), want 2", rec.PromptCount, err)
	}

	// Both clients disconnect at the end of the turn, which ends the one-shot
	// session; a later prompt to it is rejected.
	waitUntil(t, "the session to end", a.hasExited)
	late := wolf.prompt(id, "are you there?")
	out := wolf.outcome(late)
	if e2eField(out, "status") != "rejected" || e2eField(out, "reason") != sessionPromptNotLive {
		t.Errorf("prompt to the ended session: %s\nwant rejected: %s", out, sessionPromptNotLive)
	}
	if n := a.promptsN(); n != 2 {
		t.Errorf("agent saw %d prompts, want 2", n)
	}
}

// TestSessionPromptE2EQueuesMidTurn: prompts sent while the opening turn is
// running are queued, not sent, and delivered in order on the same ACP
// session once it ends. The daemon's attachment keeps the one-shot session
// up when the primer leaves at the end of the opening turn.
func TestSessionPromptE2EQueuesMidTurn(t *testing.T) {
	e := newE2EEnv(t)
	const id = "task-long-build"
	a := newE2EAgent(t, e.sessions, id)
	release := make(chan struct{})
	var released atomic.Bool
	a.onPrompt = func(n int, reqID json.RawMessage, sid string) {
		if n == 1 {
			a.chunk(sid, "building")
			<-release
			a.chunk(sid, "built")
			a.answer(reqID, "end_turn")
			return
		}
		if !released.Load() {
			t.Errorf("prompt %d delivered while the opening turn was running", n)
		}
		a.chunk(sid, fmt.Sprintf("ack %d", n))
		a.answer(reqID, "end_turn")
	}
	e.track(t, id)
	waitUntil(t, "the opening prompt", func() bool { return a.promptsN() == 1 })

	op := e.caller(t, "wm-p-wolf", agent.WolfAgent)
	first := op.prompt(id, "first")
	second := op.prompt(id, "second")
	e.waitAudit(t, "session_prompt_queued", "msg="+first, "ahead=0")
	e.waitAudit(t, "session_prompt_queued", "msg="+second, "ahead=1")
	time.Sleep(100 * time.Millisecond)
	if n := a.promptsN(); n != 1 {
		t.Fatalf("agent saw %d prompts mid-turn, want 1", n)
	}
	for _, msg := range []string{first, second} {
		if _, err := e.po.Get(msg); err != nil {
			t.Fatalf("%s closed mid-turn (%v), want still open", msg, err)
		}
	}

	released.Store(true)
	close(release)
	for _, msg := range []string{first, second} {
		if out := op.outcome(msg); e2eField(out, "status") != "delivered" {
			t.Fatalf("%s: %s\nwant delivered", msg, out)
		}
	}
	waitUntil(t, "both queued prompts", func() bool { return a.promptsN() == 3 })
	_, prompts := a.seen()
	for i, want := range []string{"first", "second"} {
		if p := prompts[i+1]; p.Text != want || p.SessionID != "acp-"+id || !p.Injected {
			t.Errorf("prompt %d = %+v, want %q injected on acp-%s", i+2, p, want, id)
		}
	}
	if n := a.count("session/new"); n != 1 {
		t.Errorf("session/new sent %d times, want 1", n)
	}
	e.waitAudit(t, "session_prime_turn_ended", "session="+id)
	if _, ok := e.auditLine("session_prompt_rejected"); ok {
		t.Errorf("a queued prompt was rejected:\n%s", e.buf.String())
	}
	waitUntil(t, "the session to end after the last turn", a.hasExited)
}

// TestSessionPromptE2ERefusals: a task agent may not prompt another session,
// whether post-office refuses it (prompt_session) or the message reaches the
// inbox anyway (the daemon re-checks); a prompt to an unknown session is
// rejected. The target agent sees none of them.
func TestSessionPromptE2ERefusals(t *testing.T) {
	e := newE2EEnv(t)
	const id = "task-quiet"
	a := newE2EAgent(t, e.sessions, id)
	e.track(t, id)
	waitUntil(t, "the opening turn", func() bool { _, ok := e.auditLine("session_prime_turn_ended", "session="+id); return ok })

	peer := e.caller(t, "acp-task-other", agent.TaskAgent)
	out := peer.call("prompt_session", map[string]any{"session_id": id, "text": "do my work", "wait_seconds": 0})
	if e2eField(out, "status") != "rejected" || !strings.Contains(e2eField(out, "reason"), "only the operator, the wolf and the workingman agent") {
		t.Errorf("task agent's prompt_session: %s\nwant rejected", out)
	}

	// Past post-office (an older server, a hand-written message): the daemon
	// refuses it too.
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.SessionPromptKind, From: taskSender, Recipient: postoffice.SessionRecipient(id), Body: "do my work",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.po.Put(m); err != nil {
		t.Fatal(err)
	}
	if r := e.resolution(t, m.ID); r.Outcome != postoffice.OutcomeRejected || r.Reason != sessionPromptNotAllowed {
		t.Errorf("task agent's prompt resolved %+v, want rejected: %s", r, sessionPromptNotAllowed)
	}
	e.waitAudit(t, "session_prompt_rejected", "target="+id, "msg="+m.ID, "reason=\""+sessionPromptNotAllowed+"\"")

	wolf := e.caller(t, "wm-p-wolf", agent.WolfAgent)
	unknown := wolf.prompt("task-no-such-session", "hello?")
	out = wolf.outcome(unknown)
	if e2eField(out, "status") != "rejected" || e2eField(out, "reason") != sessionPromptNotLive {
		t.Errorf("prompt to an unknown session: %s\nwant rejected: %s", out, sessionPromptNotLive)
	}

	if n := a.promptsN(); n != 1 {
		t.Errorf("agent saw %d prompts, want only the opening one", n)
	}
}

// quoteIfAuditNeeds renders v as the audit log writes a value.
func quoteIfAuditNeeds(v string) string {
	var b safeBuf
	audit.New(&b).Log("x", "v", v)
	_, after, _ := strings.Cut(strings.TrimSpace(b.String()), " x v=")
	return after
}
