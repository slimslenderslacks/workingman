package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// apiFake is an api.Source (with Actions and Relays) holding a daemon's
// state as resources: what `orch tui --api` reads and writes.
type apiFake struct {
	api.Resources // nil: only the methods below are served
	api.Actions   // likewise
	hub           *api.Hub

	mu           sync.Mutex
	projects     []map[string]any
	tasks        map[string][]map[string]any
	sessions     []map[string]any
	messages     []map[string]any
	interactive  []map[string]any
	calls        []string
	ifMatch      []string
	actionErr    error
	actionResult api.WriteResult
	relays       map[string]*fakeRelay
}

func (f *apiFake) DaemonInfo() any  { return map[string]any{"pid": 1} }
func (f *apiFake) Snapshot(int) any { return map[string]any{} }
func (f *apiFake) Cursor() uint64   { return f.hub.Cursor() }
func (f *apiFake) Events() *api.Hub { return f.hub }
func (f *apiFake) lock() func()     { f.mu.Lock(); return f.mu.Unlock }
func anys[T any](in []T) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

// state is the hub's full replay: the lists, as created events, as the
// daemon's publisher has it.
func (f *apiFake) state() []api.Event {
	defer f.lock()()
	var evs []api.Event
	for _, p := range f.projects {
		evs = append(evs, api.NewEvent(api.EventProjectCreated, p["id"].(string), api.CauseDaemon, p))
	}
	for id, ts := range f.tasks {
		for _, t := range ts {
			evs = append(evs, api.NewEvent(api.EventTaskCreated, id, api.CauseDaemon, t))
		}
	}
	for _, s := range f.sessions {
		evs = append(evs, api.NewEvent(api.EventSessionStarted, "", api.CauseDaemon, s))
	}
	for _, m := range f.messages {
		evs = append(evs, api.NewEvent(api.EventMessageCreated, "", api.CauseDaemon, m))
	}
	return evs
}

func (f *apiFake) record(call, ifMatch string) (api.WriteResult, error) {
	defer f.lock()()
	f.calls = append(f.calls, call)
	f.ifMatch = append(f.ifMatch, ifMatch)
	return f.actionResult, f.actionErr
}
func (f *apiFake) lastCall() (string, string) {
	defer f.lock()()
	if len(f.calls) == 0 {
		return "", ""
	}
	return f.calls[len(f.calls)-1], f.ifMatch[len(f.ifMatch)-1]
}

func (f *apiFake) Projects(context.Context, api.ProjectQuery) ([]any, error) {
	defer f.lock()()
	return anys(f.projects), nil
}
func (f *apiFake) Tasks(_ context.Context, id string, _ []string) ([]any, error) {
	defer f.lock()()
	return anys(f.tasks[id]), nil
}
func (f *apiFake) Sessions(context.Context, api.SessionQuery) ([]any, error) {
	defer f.lock()()
	return anys(f.sessions), nil
}
func (f *apiFake) Messages(context.Context, api.MessageQuery) ([]any, error) {
	defer f.lock()()
	return anys(f.messages), nil
}
func (f *apiFake) InteractiveSessions(context.Context) ([]any, error) {
	defer f.lock()()
	return anys(f.interactive), nil
}

func (f *apiFake) ProjectAction(_ context.Context, w api.WriteRequest, id, action string, req api.ProjectActionRequest) (api.WriteResult, error) {
	return f.record(fmt.Sprintf("project %s %s %s", id, action, req.Where), w.IfMatch)
}
func (f *apiFake) TaskAction(_ context.Context, w api.WriteRequest, id, name, action string, _ api.TaskActionRequest) (api.WriteResult, error) {
	return f.record(fmt.Sprintf("task %s %s %s", id, name, action), w.IfMatch)
}
func (f *apiFake) AnswerMessage(_ context.Context, w api.WriteRequest, id string, req api.AnswerRequest) (api.WriteResult, error) {
	return f.record(fmt.Sprintf("answer %s option=%q response=%q", id, req.Option, req.Response), w.IfMatch)
}
func (f *apiFake) DismissMessage(_ context.Context, w api.WriteRequest, id string) (api.WriteResult, error) {
	return f.record("dismiss "+id, w.IfMatch)
}
func (f *apiFake) SummonAgent(_ context.Context, w api.WriteRequest, kind string, _ api.SummonRequest) (api.WriteResult, error) {
	return f.record("summon "+kind, w.IfMatch)
}
func (f *apiFake) UnsummonAgent(_ context.Context, w api.WriteRequest, kind string) (api.WriteResult, error) {
	return f.record("unsummon "+kind, w.IfMatch)
}
func (f *apiFake) RestartInteractive(_ context.Context, w api.WriteRequest, name string) (api.WriteResult, error) {
	return f.record("restart "+name, w.IfMatch)
}
func (f *apiFake) DeleteInteractive(_ context.Context, w api.WriteRequest, name string) (api.WriteResult, error) {
	return f.record("delete "+name, w.IfMatch)
}

func (f *apiFake) RelaySession(_ context.Context, id string) (api.RelaySession, error) {
	defer f.lock()()
	r, ok := f.relays[id]
	if !ok {
		return api.RelaySession{}, fmt.Errorf("%w: no session %q", api.ErrNotFound, id)
	}
	return r.session(id), nil
}

// fakeRelay is a session behind the relay: a stream log, and the prompts
// its upstream got. attachDelay holds up the relay's upstream attach, which
// it makes after the client attaches.
type fakeRelay struct {
	log         string
	persistent  bool
	prompts     chan string
	attachDelay time.Duration
}

func newFakeRelay(t *testing.T, persistent bool, lines ...string) *fakeRelay {
	t.Helper()
	r := &fakeRelay{log: filepath.Join(t.TempDir(), "stream.log"), persistent: persistent, prompts: make(chan string, 4)}
	if err := os.WriteFile(r.log, []byte(strings.Join(lines, "")), 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *fakeRelay) session(id string) api.RelaySession {
	return api.RelaySession{
		ID: id, Kind: "wolf", Persistent: r.persistent, Interactive: r.persistent,
		State:   func() (api.RelayState, error) { return api.RelayState{PromptCount: 1}, nil },
		OpenLog: func(after int64) (api.LogReader, error) { return openLineLog(r.log, after) },
		Attach: func(ctx context.Context, wake func()) (api.Upstream, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(r.attachDelay):
			}
			return &fakeUp{prompts: r.prompts, done: make(chan struct{})}, nil
		},
	}
}

type fakeUp struct {
	prompts chan string
	once    sync.Once
	done    chan struct{}
}

func (u *fakeUp) Prompt(text string) error { u.prompts <- text; return nil }
func (u *fakeUp) Cancel() error            { return nil }
func (u *fakeUp) Done() <-chan struct{}    { return u.done }
func (u *fakeUp) Close() error             { u.once.Do(func() { close(u.done) }); return nil }

// lineLog is an api.LogReader over a file of whole lines.
type lineLog struct {
	f   *os.File
	br  *bufio.Reader
	pos int64
}

func openLineLog(path string, after int64) (api.LogReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(after, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return &lineLog{f: f, br: bufio.NewReader(f), pos: after}, nil
}

func (l *lineLog) Next(limit int) ([]api.LogFrame, error) {
	var out []api.LogFrame
	for len(out) < limit {
		line, err := l.br.ReadBytes('\n')
		if err != nil {
			// A partial line waits; this reader is only fed whole ones.
			return out, nil
		}
		start := l.pos
		l.pos += int64(len(line))
		out = append(out, api.LogFrame{Start: start, End: l.pos, Data: []byte(strings.TrimSuffix(string(line), "\n"))})
	}
	return out, nil
}

func (l *lineLog) Close() error { return l.f.Close() }

// apiTestServer serves f on a unix socket under a short temp dir, with its
// token beside it, and returns a client holding that token.
func apiTestServer(t *testing.T, f *apiFake) *api.Client {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "wmtui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	dir := filepath.Join(base, "wm")
	if f.hub == nil {
		f.hub = api.NewHub("e1", 0)
		f.hub.Publish(nil, f.state)
	}
	s := api.New(api.Config{Mode: api.ModeUnix, Listen: api.SocketPath(dir), TokenPath: api.TokenPath(dir)}, f)
	s.Registry = "-"
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background()) })
	t.Setenv(api.EnvToken, "")
	tok, err := api.ResolveToken("", "", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return &api.Client{Addr: s.Addr(), Token: tok}
}

const apiAlphaPath = "/nowhere/alpha/project.yaml"

func newAlphaFake() *apiFake {
	return &apiFake{
		projects: []map[string]any{{
			"id": "p_0.alpha", "work_stream": "alpha", "path": apiAlphaPath, "status": "working",
			"updated_at": "2026-12-01T10:00:00Z",
			"live":       map[string]any{"running_tasks": []string{"t1"}},
		}},
		tasks: map[string][]map[string]any{"p_0.alpha": {{
			"project": "p_0.alpha", "name": "t1", "path": "/nowhere/alpha/tasks/t1.yaml", "status": "running", "worktree": "/w/t1",
		}}},
		sessions: []map[string]any{{
			"id": "task-t1", "key": apiAlphaPath, "kind": "task", "project_path": apiAlphaPath, "task": "t1",
			"started_at": "2026-12-01T10:00:00Z", "status": "running",
		}},
		messages: []map[string]any{{
			"id": "m1", "kind": "request", "recipient": "operator", "subject": "proceed?",
			"options": []string{"yes", "no"}, "created_at": "2026-12-01T10:00:00Z", "state": "open",
		}},
		interactive: []map[string]any{{
			"name": "session-alpha", "kind": "session", "sandbox": "alpha-ship", "work_stream": "alpha",
			"cwd": "/w/alpha", "mounts": []string{"/w/alpha"}, "started_at": "2026-12-01T09:00:00Z", "status": "exited",
		}},
		relays: map[string]*fakeRelay{},
	}
}

func recv[T any](t *testing.T, ch <-chan T, ok func(T) bool) T {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case v, open := <-ch:
			if !open {
				t.Fatal("feed closed")
			}
			if ok(v) {
				return v
			}
		case <-deadline:
			t.Fatal("timed out waiting on the feed")
		}
	}
}

func TestAPIBackendReadsListsThenEvents(t *testing.T) {
	f := newAlphaFake()
	c := apiTestServer(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, err := NewAPIBackend(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	feeds := b.Open(ctx)

	// The lists come first: the project, its task, its live state.
	pv := recv(t, feeds.Projects, func(v []ProjectView) bool { return len(v) == 1 && len(v[0].Tasks) == 1 })
	if p := pv[0]; p.Name != "alpha" || p.Path != apiAlphaPath || liveSummary(p.Live) != "running: t1" || p.Tasks[0].Name != "t1" {
		t.Fatalf("project = %+v", p)
	}
	sv := recv(t, feeds.Sessions, func(v []SessionView) bool { return len(v) == 2 })
	if sv[0].ID != apiAlphaPath || sv[0].TaskName != "t1" || !sv[1].Terminal || sv[1].TabName != "session-alpha" || sv[1].Status != "exited" {
		t.Fatalf("sessions = %+v", sv)
	}
	iv := recv(t, feeds.Inbox, func(v []InboxItem) bool { return len(v) == 1 })
	if iv[0].Message.ID != "m1" || len(iv[0].Message.Options) != 2 {
		t.Fatalf("inbox = %+v", iv)
	}

	// Then the event stream: a live change arrives without a refetch.
	f.hub.Publish([]api.Event{api.NewEvent(api.EventProjectLive, "p_0.alpha", api.CauseLive, map[string]any{
		"id": "p_0.alpha", "live": map[string]any{"integrating": "t1"},
	})}, nil)
	pv = recv(t, feeds.Projects, func(v []ProjectView) bool { return len(v) == 1 && liveSummary(v[0].Live) == "integrating: t1" })
	if got := liveSummary(pv[0].Tasks[0].Live); got != "integrating" {
		t.Errorf("task live = %q, want integrating", got)
	}
}

func TestAPIBackendWrites(t *testing.T) {
	f := newAlphaFake()
	c := apiTestServer(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, err := NewAPIBackend(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	feeds := b.Open(ctx)
	recv(t, feeds.Projects, func(v []ProjectView) bool { return len(v) == 1 })

	name, err := b.Stop(apiAlphaPath)
	if err != nil || name != "alpha" {
		t.Fatalf("Stop = %q, %v", name, err)
	}
	if call, im := f.lastCall(); call != "project p_0.alpha stop " || im != "*" {
		t.Errorf("stop sent %q If-Match %q", call, im)
	}

	// A refusal reads exactly as the API words it.
	f.actionErr = fmt.Errorf("%w: review only on idle", api.ErrInvalidState)
	if _, _, err := b.Review(apiAlphaPath); err == nil || err.Error() != "invalid state: review only on idle" {
		t.Errorf("Review err = %v, want the API's message verbatim", err)
	}
	f.actionErr = nil

	if _, err := b.Claim(postoffice.Resolution{ID: "m1", Outcome: postoffice.OutcomeAnswered, Option: "yes", Response: "yes"}); err != nil {
		t.Fatal(err)
	}
	if call, _ := f.lastCall(); call != `answer m1 option="yes" response=""` {
		t.Errorf("answer sent %q", call)
	}
	if _, err := b.Claim(postoffice.Resolution{ID: "m1", Outcome: postoffice.OutcomeDismissed}); err != nil {
		t.Fatal(err)
	}
	if call, _ := f.lastCall(); call != "dismiss m1" {
		t.Errorf("dismiss sent %q", call)
	}

	l := b.Launcher()
	f.actionResult = api.WriteResult{Body: map[string]any{"kind": "session", "target": "session-alpha", "note": "opened"}}
	if target, err := l.OpenSession(ctx, apiAlphaPath); err != nil || target != "session-alpha" {
		t.Errorf("OpenSession = %q, %v", target, err)
	}
	f.actionResult = api.WriteResult{Noop: true, Body: map[string]any{"kind": "worktree", "target": "wt-t1", "already_open": true, "note": "the worktree tab for alpha/t1 is already open; switched to it"}}
	_, err = l.OpenTaskWorktreeDir(ctx, apiAlphaPath, "/nowhere/alpha/tasks/t1.yaml")
	var already *terminal.AlreadyOpenError
	if !errors.As(err, &already) || already.Title != "alpha/t1" {
		t.Errorf("OpenTaskWorktreeDir err = %v, want already open for alpha/t1", err)
	}
	if call, _ := f.lastCall(); call != "task p_0.alpha t1 open-shell" {
		t.Errorf("worktree sent %q", call)
	}
	f.actionResult = api.WriteResult{}
	if err := l.(AgentUnsummoner).UnsummonAgent(ctx, "concierge-1"); err != nil {
		t.Fatal(err)
	}
	if err := l.(InteractiveManager).DeleteSession(ctx, "session-alpha"); err != nil {
		t.Fatal(err)
	}
	if call, _ := f.lastCall(); call != "delete session-alpha" {
		t.Errorf("delete sent %q", call)
	}
	f.actionResult = api.WriteResult{Body: map[string]any{"kind": "concierge", "session": "concierge-1", "existing": false}}
	if id, existing, err := l.(ConciergeSummoner).SummonConcierge(ctx); err != nil || id != "concierge-1" || existing {
		t.Errorf("SummonConcierge = %q, %v, %v", id, existing, err)
	}
	if call, _ := f.lastCall(); call != "summon concierge" {
		t.Errorf("summon sent %q", call)
	}
	f.actionResult = api.WriteResult{Noop: true, Body: map[string]any{"kind": "concierge", "session": "concierge-1", "existing": true}}
	if id, existing, err := l.(ConciergeSummoner).SummonConcierge(ctx); err != nil || id != "concierge-1" || !existing {
		t.Errorf("SummonConcierge (running) = %q, %v, %v", id, existing, err)
	}
	f.actionResult = api.WriteResult{}
	if _, err := b.Stop("/nowhere/else/project.yaml"); err == nil {
		t.Error("a work stream the daemon does not know was stopped")
	}
}

func TestNewAPIBackendFailsFast(t *testing.T) {
	f := newAlphaFake()
	c := apiTestServer(t, f)
	ctx := context.Background()

	bad := &api.Client{Addr: c.Addr, Token: "wrong"}
	_, err := NewAPIBackend(ctx, bad)
	if err == nil || !strings.Contains(err.Error(), "orch api token") || !strings.Contains(err.Error(), c.Addr) {
		t.Errorf("wrong token: err = %v, want one naming `orch api token` and the address", err)
	}

	gone := filepath.Join(filepath.Dir(c.Addr), "nobody.sock")
	_, err = NewAPIBackend(ctx, &api.Client{Addr: gone, Token: c.Token})
	if err == nil || !strings.Contains(err.Error(), "cannot reach") || !strings.Contains(err.Error(), gone) {
		t.Errorf("no listener: err = %v, want one naming %s", err, gone)
	}
}

func TestAPIBackendACPTabsOverRelay(t *testing.T) { testACPTabsOverRelay(t, 0) }

// A message typed as soon as the tab connects, while the relay is still
// attaching to the session, is sent once it has, not dropped.
func TestAPIBackendACPTabsOverRelaySlowAttach(t *testing.T) {
	testACPTabsOverRelay(t, 300*time.Millisecond)
}

func testACPTabsOverRelay(t *testing.T, attachDelay time.Duration) {
	f := newAlphaFake()
	f.sessions = append(f.sessions,
		map[string]any{"id": "wolf-alpha", "kind": "wolf", "persistent": true, "status": "running", "acp": map[string]any{"status": "running"}},
		map[string]any{"id": "task-boot", "kind": "task", "status": "running", "acp": map[string]any{"status": "starting"}},
	)
	f.relays["wolf-alpha"] = newFakeRelay(t, true,
		`{"jsonrpc":"2.0","method":"_workingman/prompt","params":{"request":{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"go"}]}}}}`+"\n",
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}}`+"\n",
		`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`+"\n",
	)
	f.relays["wolf-alpha"].attachDelay = attachDelay
	c := apiTestServer(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, err := NewAPIBackend(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	feeds := b.Open(ctx)

	seen := map[acpEventKind]acpTabEvent{}
	var stream []acpclient.Event
	recv(t, feeds.ACP, func(ev acpTabEvent) bool {
		if ev.kind == acpTabStream {
			stream = append(stream, ev.ev)
		} else {
			seen[ev.kind] = ev
		}
		gotText := false
		for _, e := range stream {
			gotText = gotText || e.Text == "hello"
		}
		_, starting := seen[acpTabStarting]
		_, prompt := seen[acpTabPrompt]
		return gotText && starting && prompt
	})
	if a := seen[acpTabAdded]; a.id != "wolf-alpha" || !a.interactive {
		t.Errorf("added = %+v, want the wolf's tab, interactive", a)
	}
	if p := seen[acpTabPrompt]; p.text != "go" {
		t.Errorf("prompt = %q, want the recorded prompt", p.text)
	}
	if s := seen[acpTabStarting]; s.id != "task-boot" {
		t.Errorf("starting = %+v", s)
	}

	// The model keeps taking tab events; so does the test from here on.
	rest := make(chan acpTabEvent, 64)
	go func() {
		for ev := range feeds.ACP {
			rest <- ev
		}
		close(rest)
	}()

	// Typing goes to the relay as a prompt, once the turn is idle.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := b.SendACP("wolf-alpha", "more please")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SendACP: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case got := <-f.relays["wolf-alpha"].prompts:
		if got != "more please" {
			t.Errorf("upstream prompt = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the typed message never reached the relay's upstream")
	}

	// A session the daemon stops listing loses its tab.
	f.mu.Lock()
	f.sessions = f.sessions[:2]
	f.mu.Unlock()
	f.hub.Publish([]api.Event{api.NewEvent(api.EventSessionEnded, "", api.CauseSession, map[string]any{"id": "task-boot"})}, nil)
	recv(t, rest, func(ev acpTabEvent) bool { return ev.kind == acpTabRemoved && ev.id == "task-boot" })
}
