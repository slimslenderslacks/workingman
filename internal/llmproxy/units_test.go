package llmproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/capsule"
	"github.com/slimslenderslacks/work/internal/session"
)

func TestTokenAndBaseURL(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	tok := TokenFor(key, "acp-abc")
	if len(tok) != 22 || tok != TokenFor(key, "acp-abc") {
		t.Fatalf("token %q", tok)
	}
	// Fixed vector: base64url(HMAC-SHA256(key, "acp-abc"))[:22], the value
	// sbx-create.sh's openssl pipeline must reproduce.
	//   printf %s acp-abc | openssl dgst -sha256 -hmac <key> -binary |
	//     base64 | tr '+/' '-_' | tr -d '=' | cut -c1-22
	if tok != "8whnrmbyCzO2Xy9bjLR7ok" {
		t.Fatalf("token vector: %s", tok)
	}
	if tok == TokenFor(key, "acp-abd") {
		t.Fatal("tokens collide")
	}
	if !VerifyToken(key, "acp-abc", tok) || VerifyToken(key, "acp-abd", tok) || VerifyToken(key, "acp-abc", tok[:21]) || VerifyToken(nil, "acp-abc", tok) {
		t.Fatal("VerifyToken")
	}
	u, err := SandboxBaseURL("127.0.0.1:7079", key, "acp-abc")
	if err != nil || u != "http://host.docker.internal:7079/s/acp-abc/"+tok {
		t.Fatalf("url %q %v", u, err)
	}
	u, _ = SandboxBaseURL("", key, "x")
	if !strings.HasPrefix(u, "http://host.docker.internal:7079/s/x/") {
		t.Fatalf("default listen: %s", u)
	}
	for _, bad := range []string{"", "a/b", "-x", "a b", strings.Repeat("a", 64)} {
		if _, err := SandboxBaseURL("127.0.0.1:1", key, bad); err == nil {
			t.Errorf("sandbox %q accepted", bad)
		}
	}
	if _, err := SandboxBaseURL("127.0.0.1", key, "x"); err == nil {
		t.Error("listen without port accepted")
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm-proxy", "key")
	k1, err := LoadOrCreateKey(path)
	if err != nil || len(k1) != KeySize {
		t.Fatal(k1, err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	k2, _ := LoadOrCreateKey(path)
	if string(k1) != string(k2) {
		t.Fatal("key not reused")
	}
	short := filepath.Join(t.TempDir(), "short")
	_ = os.WriteFile(short, []byte("x"), 0o600)
	if _, err := LoadOrCreateKey(short); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestCheckListen(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:7079", "[::1]:7079", "localhost:1"} {
		if err := CheckListen(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{":7079", "0.0.0.0:7079", "10.0.0.1:7079", "127.0.0.1", "example.com:1"} {
		if CheckListen(bad) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestParsers(t *testing.T) {
	if h, _ := ParseAuthHeader(""); h != AuthBearer {
		t.Error("auth default")
	}
	if h, _ := ParseAuthHeader("X-API-Key"); h != AuthXAPIKey {
		t.Error("x-api-key")
	}
	if _, err := ParseAuthHeader("cookie"); err == nil {
		t.Error("bad auth header")
	}
	if m, _ := ParseContentMode("metadata"); m != ContentMetadata {
		t.Error("metadata")
	}
	if _, err := ParseContentMode("some"); err == nil {
		t.Error("bad content")
	}
	if m, _ := ParseRedactMode("off"); m != RedactOff {
		t.Error("redact off")
	}
	if m, _ := ParseRedactMode(""); m != RedactOn {
		t.Error("redact default")
	}
	for in, want := range map[string]int64{"32MiB": 32 << 20, "256KiB": 256 << 10, "8mb": 8 << 20, "1024": 1024, "1 GiB": 1 << 30} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s → %d %v", in, got, err)
		}
	}
	if _, err := ParseSize("lots"); err == nil {
		t.Error("bad size")
	}
}

func TestParseCredentialRef(t *testing.T) {
	ctx := context.Background()
	t.Setenv("WM_TEST_CRED", " sk-live \n")
	load, pass, err := ParseCredentialRef("env:WM_TEST_CRED", nil)
	if err != nil || pass {
		t.Fatal(err)
	}
	if v, _ := load(ctx); v != "sk-live" {
		t.Fatalf("env value %q", v)
	}
	t.Setenv("WM_TEST_EMPTY", "")
	load, _, _ = ParseCredentialRef("env:WM_TEST_EMPTY", nil)
	if _, err := load(ctx); err == nil {
		t.Fatal("empty env accepted")
	}

	dir := t.TempDir()
	f := filepath.Join(dir, "cred")
	_ = os.WriteFile(f, []byte("filecred\n"), 0o644)
	load, _, _ = ParseCredentialRef("file:"+f, nil)
	if _, err := load(ctx); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("0644 file accepted: %v", err)
	}
	_ = os.Chmod(f, 0o600)
	if v, err := load(ctx); err != nil || v != "filecred" {
		t.Fatalf("file %q %v", v, err)
	}

	if _, pass, err := ParseCredentialRef("passthrough", nil); err != nil || !pass {
		t.Fatal("passthrough")
	}
	if _, _, err := ParseCredentialRef("op://v/i/f", nil); err == nil {
		t.Fatal("op:// without a client accepted")
	}
	load, _, err = ParseCredentialRef("op://v/i/f", fakeOP{v: "opsecret"})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := load(ctx); v != "opsecret" {
		t.Fatalf("op value %q", v)
	}
	load, _, _ = ParseCredentialRef("op://v/i/f", fakeOP{err: errors.New("denied")})
	if _, err := load(ctx); err == nil || strings.Contains(err.Error(), "opsecret") {
		t.Fatalf("op error %v", err)
	}
	for _, bad := range []string{"", "plain", "env:", "file:"} {
		if _, _, err := ParseCredentialRef(bad, nil); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

type fakeOP struct {
	v   string
	err error
}

func (f fakeOP) Resolve(context.Context, string) (string, error) { return f.v, f.err }

func TestParseRequestNormalizes(t *testing.T) {
	body := `{
	  "model": "claude-opus-5-5",
	  "stream": true,
	  "metadata": {"user_id": "user_abc_account__session_1234-5678"},
	  "system": [{"type":"text","text":"You are Claude Code."},{"type":"text","text":"Be brief."}],
	  "tools": [{"name":"Bash"}],
	  "messages": [
	    {"role":"user","content":"hello"},
	    {"role":"assistant","content":[
	      {"type":"thinking","thinking":"hmm","signature":"sig"},
	      {"type":"text","text":"Running it."},
	      {"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}
	    ]},
	    {"role":"user","content":[
	      {"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"a.go"},{"type":"image"}]},
	      {"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":"boom"},
	      {"type":"text","text":"now this"},
	      {"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},
	      {"type":"document","title":"spec.pdf","source":{"media_type":"application/pdf"}}
	    ]}
	  ]
	}`
	r, err := parseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if r.Model != "claude-opus-5-5" || !r.Stream || r.SessionID != "1234-5678" {
		t.Fatalf("%+v", r)
	}
	want := []capsule.Message{
		{Role: "system", Content: "You are Claude Code.\nBe brief."},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "Running it.", ToolCalls: []capsule.ToolCall{{Name: "Bash", ID: "toolu_1", Arguments: map[string]any{"command": "ls"}}}},
		{Role: "tool", ToolCallID: "toolu_1", Content: "a.go\n[image]"},
		{Role: "tool", ToolCallID: "toolu_2", Content: "[error] boom"},
		{Role: "user", Content: "now this\n[image]\n[document: spec.pdf]"},
	}
	if got, w := jsonOf(r.Messages), jsonOf(want); got != w {
		t.Fatalf("messages\n got %s\nwant %s", got, w)
	}
}

func TestSessionFromUserID(t *testing.T) {
	if s := sessionFromUserID(`{"device_id":"d","session_id":"sess-9"}`); s != "sess-9" {
		t.Fatal(s)
	}
	if s := sessionFromUserID("plain"); s != "" {
		t.Fatal(s)
	}
}

func TestSSEParserSplitChunks(t *testing.T) {
	stream := sseStream("claude-opus-5-5", "Hello, world", true)
	res := &parsedResponse{}
	p := newSSEParser(res, 1<<20)
	// Feed one byte at a time: frames split anywhere must still parse.
	for i := range len(stream) {
		p.Write([]byte{stream[i]})
	}
	p.Close()
	if res.Answer.String() != "Hello, world" || !res.Stopped || res.Model != "claude-opus-5-5" || res.StopReason != "tool_use" {
		t.Fatalf("%+v answer=%q", res, res.Answer.String())
	}
	if res.Usage.prompt() != 10+5+100 || res.Usage.OutputTokens != 42 {
		t.Fatalf("usage %+v", res.Usage)
	}
	if len(res.ToolCalls) != 1 || jsonOf(res.ToolCalls[0].Arguments) != `{"command":"ls -la"}` {
		t.Fatalf("tool calls %s", jsonOf(res.ToolCalls))
	}
}

func TestShaperRedactsTruncatesAndBlanks(t *testing.T) {
	sh := shaper{content: ContentFull, redact: RedactOn, maxContent: 40, maxEvent: 1 << 20}
	in := "export GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	out := sh.text(in)
	if strings.Contains(out, "ghp_") || !strings.Contains(out, "GITHUB_TOKEN") {
		t.Fatalf("redact: %q", out)
	}
	long := strings.Repeat("é", 50) // 100 bytes
	got := sh.text(long)
	if !strings.HasSuffix(got, "…[truncated 60 bytes]") || !strings.HasPrefix(got, strings.Repeat("é", 20)) {
		t.Fatalf("truncate: %q", got)
	}
	args := sh.args(map[string]any{"cmd": "curl -H 'Authorization: Bearer abcdefghijklmnop'", "n": 3.0, "list": []any{"sk-abcdefghijklmnopqrstuv"}})
	if j := jsonOf(args); strings.Contains(j, "abcdefghijklmnop") || !strings.Contains(j, `"n":3`) {
		t.Fatalf("args: %s", j)
	}
	off := shaper{content: ContentFull, redact: RedactOff, maxContent: 1 << 20}
	if off.text(in) != in {
		t.Fatal("redact off changed text")
	}
	meta := shaper{content: ContentMetadata, redact: RedactOn, maxContent: 1 << 20, maxEvent: 1 << 20}
	msgs := meta.messages([]capsule.Message{{Role: "assistant", Content: "secret plan", ToolCalls: []capsule.ToolCall{{Name: "Bash", ID: "t1", Arguments: map[string]any{"cmd": "rm"}}}}, {Role: "tool", ToolCallID: "t1", Content: "out"}})
	if j := jsonOf(msgs); j != `[{"role":"assistant","content":"","toolCalls":[{"name":"Bash","id":"t1","arguments":{}}]},{"role":"tool","content":"","toolCallId":"t1"}]` {
		t.Fatalf("metadata: %s", j)
	}
	if e := meta.errMessage(strings.Repeat("x", 2000)); len(e) > maxErrorMessage+40 {
		t.Fatalf("error message not capped: %d", len(e))
	}
}

func TestElideKeepsSystemFirstUserAndTail(t *testing.T) {
	var msgs []capsule.Message
	msgs = append(msgs, capsule.Message{Role: "system", Content: "sys"})
	for i := range 40 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, capsule.Message{Role: role, Content: strings.Repeat(string(rune('a'+i%26)), 200)})
	}
	out := elide(msgs, 3000)
	if encodedSize(out) > 3000 {
		t.Fatalf("still %d bytes", encodedSize(out))
	}
	if out[0].Content != "sys" || out[1].Content != msgs[1].Content {
		t.Fatal("system prompt or first user message dropped")
	}
	if !strings.HasPrefix(out[2].Content, "[workingman: ") || !strings.HasSuffix(out[2].Content, " messages elided]") {
		t.Fatalf("marker %q", out[2].Content)
	}
	tail := out[len(out)-keepTail:]
	for i, m := range tail {
		if m.Content != msgs[len(msgs)-keepTail+i].Content {
			t.Fatal("tail not kept")
		}
	}
	if len(elide(msgs[:3], 1<<20)) != 3 {
		t.Fatal("small conversation changed")
	}
	// Kept messages alone too big: contents are cut to fit.
	huge := []capsule.Message{{Role: "user", Content: strings.Repeat("x", 10000)}, {Role: "assistant", Content: strings.Repeat("y", 10000)}}
	if out := elide(huge, 2000); encodedSize(out) > 2000 {
		t.Fatalf("huge kept messages: %d bytes", encodedSize(out))
	}
}

type fakeLister struct {
	ss    []session.Session
	calls int
}

func (f *fakeLister) List() ([]session.Session, error) { f.calls++; return f.ss, nil }

func TestSessionResolver(t *testing.T) {
	dir := t.TempDir()
	taskPath := filepath.Join(dir, "ws1", "tasks", "00-do-it.yaml")
	_ = os.MkdirAll(filepath.Dir(taskPath), 0o755)
	_ = os.WriteFile(taskPath, []byte("name: do-it\ndescription: x\nstatus: running\n"), 0o644)
	l := &fakeLister{ss: []session.Session{
		{ID: "old", SandboxName: "ws1-do-it", Kind: "planning"},
		{ID: "s1", SandboxName: "ws1-do-it", Kind: "task", ProjectPath: filepath.Join(dir, "ws1", "project.yaml"), TaskPath: taskPath},
		{ID: "s2", SandboxName: "session-ws2", Kind: "session"},
	}}
	now := time.Unix(100, 0)
	r := newSessionResolver(l)
	r.now = func() time.Time { return now }
	got := r.Resolve("ws1-do-it")
	if got != (Identity{Sandbox: "ws1-do-it", Session: "s1", Kind: "task", Project: "ws1", Task: "do-it"}) {
		t.Fatalf("%+v", got)
	}
	if got := r.Resolve("session-ws2"); got.Project != "ws2" || got.Session != "s2" {
		t.Fatalf("%+v", got)
	}
	// Unknown: name only, and a rescan at most once a second.
	calls := l.calls
	if got := r.Resolve("sbx-create-thing"); got != (Identity{Sandbox: "sbx-create-thing"}) {
		t.Fatalf("%+v", got)
	}
	r.Resolve("sbx-create-thing")
	if l.calls-calls > 1 {
		t.Fatalf("%d rescans for two misses within a second", l.calls-calls)
	}
	// A new session appears; a miss a second later finds it.
	l.ss = append(l.ss, session.Session{ID: "s3", SandboxName: "acp-new", Kind: "wolf"})
	now = now.Add(2 * time.Second)
	if got := r.Resolve("acp-new"); got.Session != "s3" {
		t.Fatalf("%+v", got)
	}
	if got := fromName("session-ws9"); got.Project != "ws9" || got.Kind != "session" {
		t.Fatalf("%+v", got)
	}
}
