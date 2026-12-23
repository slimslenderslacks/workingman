package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unixWriteServer serves fakeActions on a real unix socket under a
// workingman-style directory (socket and api/token side by side), and
// returns a client whose token is resolved from the socket.
func unixWriteServer(t *testing.T) (*fakeActions, *Client) {
	t.Helper()
	dir := filepath.Join(shortTempDir(t), "wm")
	src := &fakeActions{result: WriteResult{Body: map[string]string{"ok": "yes"}, ETag: `"pj-1"`}}
	s := New(Config{Mode: ModeUnix, Listen: SocketPath(dir), TokenPath: TokenPath(dir)}, src)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background()) })
	t.Setenv(EnvToken, "")
	tok, err := ResolveToken("", "", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return src, &Client{Addr: s.Addr(), Token: tok}
}

func (f *fakeActions) lastCall() (string, WriteRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return "", WriteRequest{}
	}
	return f.calls[len(f.calls)-1], f.reqs[len(f.reqs)-1]
}

func TestClientWriteHelpers(t *testing.T) {
	src, c := unixWriteServer(t)
	ctx := context.Background()
	yes := true
	desc := "new text"
	for _, tc := range []struct {
		name string
		do   func() (WriteResponse, error)
		want string
	}{
		{"stop", func() (WriteResponse, error) {
			return c.ProjectAction(ctx, "p_0.x", ActionStop, ProjectActionRequest{}, WriteOptions{IfMatch: `"pj-0"`})
		}, `action p_0.x stop ""`},
		{"wolf", func() (WriteResponse, error) {
			return c.ProjectAction(ctx, "p_0.x", ActionWolf, ProjectActionRequest{Reason: "stuck"}, WriteOptions{IfMatch: "*"})
		}, `action p_0.x wolf "stuck"`},
		{"open-shell", func() (WriteResponse, error) {
			return c.ProjectAction(ctx, "p_0.x", ActionOpenShell, ProjectActionRequest{Where: ShellOrch}, WriteOptions{})
		}, `action p_0.x open-shell ""`},
		{"retry", func() (WriteResponse, error) {
			return c.TaskAction(ctx, "p_0.x", "t1", ActionRetry, TaskActionRequest{ResetAttempts: true, Note: "go"}, WriteOptions{IfMatch: `"tk-1"`})
		}, `task p_0.x t1 retry reset=true note="go" save=-`},
		{"save-sandbox", func() (WriteResponse, error) {
			return c.TaskAction(ctx, "p_0.x", "t1", ActionSaveSandbox, TaskActionRequest{Save: &yes}, WriteOptions{})
		}, `task p_0.x t1 save-sandbox reset=false note="" save=true`},
		{"task open-session", func() (WriteResponse, error) {
			return c.TaskAction(ctx, "p_0.x", "t1", ActionOpenSession, TaskActionRequest{}, WriteOptions{})
		}, `task p_0.x t1 open-session reset=false note="" save=-`},
		{"edit", func() (WriteResponse, error) {
			return c.EditTask(ctx, "p_0.x", "t1", TaskPatch{Description: &desc, TouchesSet: true}, WriteOptions{IfMatch: `"tk-1"`})
		}, `edit p_0.x t1 description="new text" touches=null`},
		{"answer", func() (WriteResponse, error) {
			return c.AnswerMessage(ctx, "m1", AnswerRequest{Option: "yes"})
		}, `answer m1 "yes" ""`},
		{"dismiss", func() (WriteResponse, error) { return c.DismissMessage(ctx, "m2") }, "dismiss m2"},
		{"summon", func() (WriteResponse, error) { return c.SummonAgent(ctx, "concierge") }, "summon concierge"},
		{"summon placed", func() (WriteResponse, error) {
			return c.SummonAgentWith(ctx, "concierge", SummonRequest{Placement: "panel"})
		}, "summon concierge placement=panel"},
		{"unsummon", func() (WriteResponse, error) { return c.UnsummonAgent(ctx, "sleepy-head") }, "unsummon sleepy-head"},
		{"restart", func() (WriteResponse, error) { return c.RestartInteractive(ctx, "s1") }, "restart-interactive s1"},
		{"delete", func() (WriteResponse, error) { return c.DeleteInteractive(ctx, "s1") }, "delete-interactive s1"},
	} {
		res, err := tc.do()
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if res.Status != http.StatusAccepted || res.Noop() || res.ETag != `"pj-1"` {
			t.Errorf("%s: status %d etag %q", tc.name, res.Status, res.ETag)
		}
		var body map[string]string
		if json.Unmarshal(res.Body, &body) != nil || body["ok"] != "yes" {
			t.Errorf("%s: body %s", tc.name, res.Body)
		}
		if got, w := src.lastCall(); got != tc.want || w.Client != "bearer" {
			t.Errorf("%s: call %q by %q, want %q", tc.name, got, w.Client, tc.want)
		}
	}
	if _, w := src.lastCall(); w.IfMatch != "" {
		t.Errorf("If-Match leaked into a write without it: %q", w.IfMatch)
	}

	src.result.Noop = true
	res, err := c.DismissMessage(ctx, "m3")
	if err != nil || res.Status != http.StatusOK || !res.Noop() {
		t.Errorf("noop dismiss = %+v, %v", res, err)
	}
}

func TestClientDo(t *testing.T) {
	src, c := unixWriteServer(t)
	var out map[string]string
	if err := c.Do(context.Background(), http.MethodPost, Prefix+"/projects/p_0.x/intake", QueueIntakeRequest{Name: "a", Body: "do it"}, &out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != "yes" {
		t.Errorf("out = %v", out)
	}
	if got, _ := src.lastCall(); got != `intake p_0.x a "do it"` {
		t.Errorf("call = %q", got)
	}
	// A nil out discards the body.
	if err := c.Do(context.Background(), http.MethodDelete, Prefix+"/projects/p_0.x/intake/a", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestClientWriteErrors(t *testing.T) {
	src, c := unixWriteServer(t)
	ctx := context.Background()

	// The guard rule: stop needs If-Match.
	_, err := c.ProjectAction(ctx, "p_0.x", ActionStop, ProjectActionRequest{}, WriteOptions{})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusPreconditionRequired || se.Code != CodePreconditionRequired {
		t.Fatalf("stop without If-Match = %v", err)
	}

	// The action's refusal text reaches the caller as is.
	src.err = WithCurrent(fmt.Errorf("%w: review only on idle", ErrInvalidState), map[string]string{"status": "running"})
	_, err = c.ProjectAction(ctx, "p_0.x", ActionReview, ProjectActionRequest{}, WriteOptions{IfMatch: `"pj-0"`})
	if !errors.As(err, &se) || se.Status != http.StatusConflict || se.Code != CodeInvalidState {
		t.Fatalf("refused review = %v", err)
	}
	if Message(err) != "invalid state: review only on idle" {
		t.Errorf("Message = %q", Message(err))
	}
	var cur map[string]string
	if json.Unmarshal(se.Current, &cur) != nil || cur["status"] != "running" {
		t.Errorf("Current = %s", se.Current)
	}
	if errors.Is(err, ErrUnauthorized) {
		t.Error("a 409 matches ErrUnauthorized")
	}
	if Message(errors.New("plain")) != "plain" {
		t.Error("Message of a plain error")
	}

	// A wrong token is a 401 the caller can tell apart.
	bad := &Client{Addr: c.Addr, Token: "nope"}
	if _, err := bad.DismissMessage(ctx, "m1"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("wrong token = %v, want ErrUnauthorized", err)
	}
	var out any
	if err := bad.Get(ctx, Prefix+"/status", &out); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("wrong token on Get = %v, want ErrUnauthorized", err)
	}
}

func TestTaskPatchMarshalRoundTrip(t *testing.T) {
	desc, deps, touches, harness := "d", []string{"a"}, []string{"x/**"}, "claude-acp-java"
	for _, p := range []TaskPatch{
		{Description: &desc},
		{Harness: &harness},
		{DependsOn: &deps, TouchesSet: true, Touches: &touches},
		{TouchesSet: true},
	} {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var back TaskPatch
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		again, _ := json.Marshal(back)
		if string(again) != string(b) {
			t.Errorf("round trip %s -> %s", b, again)
		}
	}
	if b, _ := json.Marshal(TaskPatch{TouchesSet: true}); string(b) != `{"touches":null}` {
		t.Errorf("touches null = %s", b)
	}
	// "harness": null clears the harness, like "".
	var cleared TaskPatch
	if err := json.Unmarshal([]byte(`{"harness":null}`), &cleared); err != nil || cleared.Harness == nil || *cleared.Harness != "" || cleared.Empty() {
		t.Errorf("harness null = %+v, %v", cleared, err)
	}
}

// fakeResources records the list queries it gets.
type fakeResources struct {
	Resources
	got []string
}

func (f *fakeResources) Projects(_ context.Context, q ProjectQuery) ([]any, error) {
	f.got = append(f.got, fmt.Sprintf("projects status=%v hidden=%s root=%d q=%s", q.Status, q.Hidden, q.Root, q.Q))
	return []any{map[string]any{"id": "p_0.x", "name": "x"}}, nil
}

func (f *fakeResources) Tasks(_ context.Context, project string, status []string) ([]any, error) {
	f.got = append(f.got, fmt.Sprintf("tasks %s %v", project, status))
	return []any{map[string]any{"name": "t1", "status": "ready"}}, nil
}

func (f *fakeResources) Sessions(_ context.Context, q SessionQuery) ([]any, error) {
	live := "-"
	if q.Live != nil {
		live = fmt.Sprint(*q.Live)
	}
	f.got = append(f.got, fmt.Sprintf("sessions project=%s kind=%v live=%s", q.Project, q.Kind, live))
	return nil, nil
}

func (f *fakeResources) Messages(_ context.Context, q MessageQuery) ([]any, error) {
	f.got = append(f.got, fmt.Sprintf("messages %s %s", q.State, q.Since.Format(time.RFC3339)))
	return []any{map[string]any{"id": "m1"}}, nil
}

func (f *fakeResources) Agents(context.Context) ([]any, error) {
	f.got = append(f.got, "agents")
	return []any{map[string]any{"kind": "workingman"}}, nil
}

func (f *fakeResources) InteractiveSessions(context.Context) ([]any, error) {
	f.got = append(f.got, "interactive")
	return []any{map[string]any{"name": "s1"}}, nil
}

func TestClientLists(t *testing.T) {
	res := &fakeResources{}
	s, tok := newTestServer(t, &fakeSource{Resources: res, cursor: 7})
	ts := httptest.NewServer(s.Handler(""))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	c := &Client{Addr: "localhost:" + u.Port(), Token: tok}
	ctx := context.Background()

	type project struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	ps, err := ListProjects[project](ctx, c, ProjectQuery{Status: []string{"working", "blocked"}, Hidden: HiddenAny, Root: -1, Q: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.Items) != 1 || ps.Items[0] != (project{"p_0.x", "x"}) || ps.Cursor != 7 {
		t.Errorf("projects = %+v", ps)
	}
	if _, err := ListProjects[json.RawMessage](ctx, c, ProjectQuery{Root: 0}); err != nil {
		t.Fatal(err)
	}
	ts1, err := ListTasks[map[string]any](ctx, c, "p_0.x", "ready", "running")
	if err != nil || len(ts1.Items) != 1 || ts1.Items[0]["name"] != "t1" {
		t.Errorf("tasks = %+v, %v", ts1, err)
	}
	live := true
	ss, err := ListSessions[json.RawMessage](ctx, c, SessionQuery{Project: "p_0.x", Kind: []string{"task"}, Live: &live})
	if err != nil || ss.Items == nil || len(ss.Items) != 0 {
		t.Errorf("sessions = %+v, %v (want an empty, non-nil list)", ss, err)
	}
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ListMessages[json.RawMessage](ctx, c, MessageQuery{State: MessagesAll, Since: since}); err != nil {
		t.Fatal(err)
	}
	if _, err := ListMessages[json.RawMessage](ctx, c, MessageQuery{}); err != nil {
		t.Fatal(err)
	}
	if l, err := ListAgents[map[string]any](ctx, c); err != nil || l.Items[0]["kind"] != "workingman" {
		t.Errorf("agents = %+v, %v", l, err)
	}
	if l, err := ListInteractiveSessions[map[string]any](ctx, c); err != nil || l.Items[0]["name"] != "s1" {
		t.Errorf("interactive = %+v, %v", l, err)
	}
	want := []string{
		"projects status=[working blocked] hidden=any root=-1 q=x",
		"projects status=[] hidden=false root=0 q=",
		"tasks p_0.x [ready running]",
		"sessions project=p_0.x kind=[task] live=true",
		"messages all 2026-12-01T00:00:00Z",
		"messages open 0001-01-01T00:00:00Z",
		"agents",
		"interactive",
	}
	if got := strings.Join(res.got, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("queries:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	if _, err := ListProjects[project](ctx, c, ProjectQuery{Root: -1, Hidden: "maybe"}); err == nil {
		t.Error("a bad query passed")
	} else if se := (*StatusError)(nil); !errors.As(err, &se) || se.Code != CodeBadRequest {
		t.Errorf("bad query = %v", err)
	}
}

func TestResolveToken(t *testing.T) {
	dir := t.TempDir()
	sock := SocketPath(dir)
	if _, _, err := EnsureToken(TokenPath(dir), false); err != nil {
		t.Fatal(err)
	}
	dirTok, _ := ReadToken(TokenPath(dir))
	file := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(file, []byte("from-file\n"), 0o600)

	t.Setenv(EnvToken, "from-env")
	for _, tc := range []struct {
		name, tok, file, addr, want string
	}{
		{"explicit wins", " explicit ", file, sock, "explicit"},
		{"file next", "", file, sock, "from-file"},
		{"env next", "", "", sock, "from-env"},
	} {
		got, err := ResolveToken(tc.tok, tc.file, tc.addr)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	if _, err := ResolveToken("", filepath.Join(dir, "missing"), sock); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing named file = %v, want not-exist (no fallback)", err)
	}

	t.Setenv(EnvToken, "")
	if got, err := ResolveToken("", "", sock); err != nil || got != dirTok {
		t.Errorf("beside the socket: %q, %v; want %q", got, err, dirTok)
	}
	if _, err := ResolveToken("", "", "127.0.0.1:7078"); err == nil || !strings.Contains(err.Error(), EnvToken) {
		t.Errorf("loopback without a token = %v", err)
	}
}
