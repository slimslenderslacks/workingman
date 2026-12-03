package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/llmproxy"
	"github.com/slimslenderslacks/work/internal/onepassword"
	"github.com/slimslenderslacks/work/internal/session"
)

// parseProxyFlags parses args (and env) into llmProxyFlags.
func parseProxyFlags(t *testing.T, env map[string]string, args ...string) *llmProxyFlags {
	t.Helper()
	fs := flag.NewFlagSet("orch", flag.ContinueOnError)
	f := registerLLMProxyFlags(fs, func(k string) string { return env[k] })
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLLMProxyFlagsDefaultToEnv(t *testing.T) {
	f := parseProxyFlags(t, nil)
	if f.enabled || f.listen != "127.0.0.1:7079" || f.upstream != "https://llm.es.atko.services" || f.fallback != "gateway" || f.content != "full" || f.redact != "on" {
		t.Errorf("defaults = %+v", f)
	}
	f = parseProxyFlags(t, map[string]string{
		"WORKINGMAN_LLM_PROXY": "1", "WORKINGMAN_LLM_PROXY_LISTEN": "127.0.0.1:9", "WORKINGMAN_LLM_PROXY_CREDENTIAL_REF": "env:K",
		"WORKINGMAN_LLM_PROXY_FALLBACK": "fail", "WORKINGMAN_CAPSULE_ENDPOINT": "https://c", "WORKINGMAN_CAPSULE_CONTENT": "metadata",
	})
	if !f.enabled || f.listen != "127.0.0.1:9" || f.credRef != "env:K" || f.fallback != "fail" || f.capsuleEndpoint != "https://c" || f.content != "metadata" {
		t.Errorf("from env = %+v", f)
	}
	// A flag beats its env var.
	f = parseProxyFlags(t, map[string]string{"WORKINGMAN_LLM_PROXY_LISTEN": "127.0.0.1:9"}, "--llm-proxy-listen", "127.0.0.1:8")
	if f.listen != "127.0.0.1:8" {
		t.Errorf("listen = %q", f.listen)
	}
}

type proxyHarness struct {
	auditBuf *bytes.Buffer
	audit    *audit.Logger
	upstream *httptest.Server
	gotAuth  chan string
	sessions string
}

func newProxyHarness(t *testing.T) *proxyHarness {
	t.Helper()
	h := &proxyHarness{auditBuf: &bytes.Buffer{}, gotAuth: make(chan string, 8), sessions: t.TempDir()}
	h.audit = audit.New(h.auditBuf)
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.gotAuth <- r.Header.Get("Authorization") + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(h.upstream.Close)
	return h
}

func (h *proxyHarness) deps() llmProxyDeps {
	return llmProxyDeps{audit: h.audit, sessionsRoot: h.sessions, healthInterval: -1, bypassScanEvery: 10 * time.Millisecond}
}

func (h *proxyHarness) auditText() string { return h.auditBuf.String() }

// With --llm-proxy and an env: credential the proxy listens on loopback,
// forwards with the credential, answers a sandbox's healthz, hands the
// runner the URL config, and stops cleanly; the audit log has the ref and
// never the credential.
func TestStartLLMProxyForwardsAndStops(t *testing.T) {
	h := newProxyHarness(t)
	t.Setenv("TEST_LLM_KEY", "sk-live-very-secret")
	keyPath := filepath.Join(t.TempDir(), "key")
	f := parseProxyFlags(t, nil, "--llm-proxy", "--llm-proxy-listen", "127.0.0.1:0", "--llm-proxy-upstream", h.upstream.URL,
		"--llm-proxy-credential-ref", "env:TEST_LLM_KEY", "--llm-proxy-key", keyPath)
	rt := startLLMProxy(context.Background(), f, h.deps())
	if rt == nil || rt.srv == nil {
		t.Fatalf("proxy not started: %+v\n%s", rt, h.auditText())
	}
	defer rt.stop()

	rc := rt.runnerConfig()
	if !rc.Enabled() || rc.Listen != rt.listen || rc.Fallback != "gateway" {
		t.Fatalf("runner config = %+v", rc)
	}
	u, err := rc.URLFor("acp-x")
	if err != nil {
		t.Fatal(err)
	}
	// Reach it as the sandbox would, but on loopback.
	local := strings.Replace(u, "host.docker.internal", "127.0.0.1", 1)
	resp, err := http.Get(local + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("healthz = %d", resp.StatusCode)
	}
	resp, err = http.Post(local+"/v1/messages/count_tokens", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := <-h.gotAuth; got != "Bearer sk-live-very-secret /v1/messages/count_tokens" {
		t.Errorf("upstream got %q", got)
	}
	// A wrong token never reaches upstream.
	resp, _ = http.Get(strings.Replace(local, "/acp-x/", "/acp-y/", 1) + "/healthz")
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("other sandbox's token: %d", resp.StatusCode)
	}

	snap := rt.snapshot()
	if !snap.Enabled || snap.Listen != rt.listen || snap.RequestsTotal != 1 || snap.RequestsByStatus["200"] != 1 || snap.TokenRejectedTotal != 1 || snap.CredentialRef != "env:TEST_LLM_KEY" || snap.Capsule.Enabled {
		t.Errorf("snapshot = %+v", snap)
	}
	b, _ := json.Marshal(snap)
	if strings.Contains(string(b), "sk-live") {
		t.Errorf("snapshot leaks the credential: %s", b)
	}
	if rt.statusLine() != rt.listen {
		t.Errorf("status line %q", rt.statusLine())
	}

	rt.stop()
	rt.stop() // idempotent
	if _, err := http.Get(local + "/healthz"); err == nil {
		t.Error("still listening after stop")
	}
	text := h.auditText()
	if !strings.Contains(text, "llm_proxy_started") || !strings.Contains(text, "credential_ref=env:TEST_LLM_KEY") {
		t.Errorf("audit = %s", text)
	}
	if strings.Contains(text, "sk-live") {
		t.Errorf("audit leaks the credential: %s", text)
	}
	if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v %v", fi, err)
	}
}

// Off by default: nothing starts, nothing is audited, and the runner sees
// the zero config (every argv unchanged). A Capsule endpoint without the
// proxy is warned about and ignored.
func TestStartLLMProxyOff(t *testing.T) {
	h := newProxyHarness(t)
	rt := startLLMProxy(context.Background(), parseProxyFlags(t, nil), h.deps())
	if rt != nil || rt.runnerConfig().Enabled() || rt.snapshot() != nil || rt.statusLine() != "off" {
		t.Fatalf("rt = %+v", rt)
	}
	rt.stop()
	if h.auditText() != "" {
		t.Errorf("audit = %q", h.auditText())
	}
	startLLMProxy(context.Background(), parseProxyFlags(t, nil, "--capsule-endpoint", "https://agents.capsule.security"), h.deps())
	if !strings.Contains(h.auditText(), "capsule_disabled") {
		t.Errorf("audit = %q", h.auditText())
	}
}

// Every reason the proxy can't run disables it without failing the daemon.
func TestStartLLMProxyDisabled(t *testing.T) {
	busy := httptest.NewServer(http.NotFoundHandler())
	defer busy.Close()
	busyAddr := strings.TrimPrefix(busy.URL, "http://")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no credential ref", nil, "no credential ref"},
		{"empty env credential", []string{"--llm-proxy-credential-ref", "env:UNSET_LLM_KEY_FOR_TEST"}, "is empty"},
		{"op without 1Password", []string{"--llm-proxy-credential-ref", "op://v/i/f"}, "1Password"},
		{"non-loopback", []string{"--llm-proxy-credential-ref", "passthrough", "--llm-proxy-listen", "0.0.0.0:7079"}, "only listens on loopback"},
		{"port taken", []string{"--llm-proxy-credential-ref", "passthrough", "--llm-proxy-listen", busyAddr}, "listen"},
		{"bad fallback", []string{"--llm-proxy-credential-ref", "passthrough", "--llm-proxy-fallback", "maybe"}, "llm-proxy-fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProxyHarness(t)
			args := append([]string{"--llm-proxy", "--llm-proxy-key", filepath.Join(t.TempDir(), "key")}, tc.args...)
			rt := startLLMProxy(context.Background(), parseProxyFlags(t, nil, args...), h.deps())
			if rt == nil || rt.srv != nil || !strings.Contains(rt.disabled, tc.want) {
				t.Fatalf("rt = %+v, want disabled with %q", rt, tc.want)
			}
			if rt.runnerConfig().Enabled() || rt.statusLine() != "disabled" {
				t.Error("disabled proxy reaches the runner")
			}
			if s := rt.snapshot(); s.Enabled || s.DisabledReason == "" {
				t.Errorf("snapshot = %+v", s)
			}
			rt.stop()
			if !strings.Contains(h.auditText(), "llm_proxy_disabled") {
				t.Errorf("audit = %s", h.auditText())
			}
		})
	}
}

// An op:// credential is read through the 1Password resolver, once.
func TestStartLLMProxyOnePassword(t *testing.T) {
	h := newProxyHarness(t)
	fr := &fakeOP{val: "sk-from-1password"}
	deps := h.deps()
	builds := 0
	deps.opResolver = func(context.Context) (onepassword.Resolver, error) { builds++; return fr, nil }
	f := parseProxyFlags(t, nil, "--llm-proxy", "--llm-proxy-listen", "127.0.0.1:0", "--llm-proxy-upstream", h.upstream.URL,
		"--llm-proxy-credential-ref", "op://workingman-okta/LLM gateway/credential", "--llm-proxy-key", filepath.Join(t.TempDir(), "key"))
	rt := startLLMProxy(context.Background(), f, deps)
	if rt.srv == nil {
		t.Fatalf("disabled: %s", rt.disabled)
	}
	defer rt.stop()
	if builds != 1 || len(fr.refs) != 1 || fr.refs[0] != "op://workingman-okta/LLM gateway/credential" {
		t.Errorf("1Password builds=%d refs=%v", builds, fr.refs)
	}
}

type fakeOP struct {
	mu   sync.Mutex
	val  string
	refs []string
}

func (f *fakeOP) Resolve(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, ref)
	return f.val, nil
}

// A Capsule endpoint with a readable token turns publishing on; an
// unreadable token leaves the proxy forwarding with capsule_disabled.
func TestStartLLMProxyCapsule(t *testing.T) {
	t.Setenv("TEST_LLM_KEY", "k")
	t.Setenv("TEST_CAPSULE_TOKEN", "jwt")
	for _, tc := range []struct {
		name, tokenRef string
		want           bool
	}{{"token", "env:TEST_CAPSULE_TOKEN", true}, {"no token", "env:UNSET_CAPSULE_TOKEN_FOR_TEST", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProxyHarness(t)
			f := parseProxyFlags(t, nil, "--llm-proxy", "--llm-proxy-listen", "127.0.0.1:0", "--llm-proxy-upstream", h.upstream.URL,
				"--llm-proxy-credential-ref", "env:TEST_LLM_KEY", "--llm-proxy-key", filepath.Join(t.TempDir(), "key"),
				"--capsule-endpoint", "https://agents.capsule.example", "--capsule-token-ref", tc.tokenRef)
			rt := startLLMProxy(context.Background(), f, h.deps())
			if rt.srv == nil {
				t.Fatalf("proxy disabled: %s", rt.disabled)
			}
			defer rt.stop()
			s := rt.snapshot()
			if s.Capsule.Enabled != tc.want || s.Capsule.EndpointHost != "agents.capsule.example" || (s.Capsule.DisabledReason != "") == tc.want {
				t.Errorf("capsule = %+v", s.Capsule)
			}
			if !tc.want && !strings.Contains(h.auditText(), "capsule_disabled") {
				t.Errorf("audit = %s", h.auditText())
			}
			if !strings.Contains(h.auditText(), "capsule_endpoint_host=agents.capsule.example") {
				t.Errorf("llm_proxy_started without the endpoint host: %s", h.auditText())
			}
		})
	}
}

// acp-wrapper's fallbacks, recorded in session.json, are audited by the
// daemon as llm_proxy_bypassed (once each) and counted in the snapshot, as
// are the runner's own.
func TestLLMProxyBypassAudited(t *testing.T) {
	h := newProxyHarness(t)
	t.Setenv("TEST_LLM_KEY", "k")
	f := parseProxyFlags(t, nil, "--llm-proxy", "--llm-proxy-listen", "127.0.0.1:0", "--llm-proxy-upstream", h.upstream.URL,
		"--llm-proxy-credential-ref", "env:TEST_LLM_KEY", "--llm-proxy-key", filepath.Join(t.TempDir(), "key"))
	rt := startLLMProxy(context.Background(), f, h.deps())
	defer rt.stop()
	store := session.Store{Root: h.sessions}
	now := time.Now()
	if err := store.Write(session.Session{ID: "s1", SandboxName: "acp-s1", Status: session.StatusRunning, CreatedAt: now, UpdatedAt: now,
		LLMRoute: "gateway", LLMProxyBypassed: "curl exit 7"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(session.Session{ID: "s2", SandboxName: "acp-s2", Status: session.StatusRunning, CreatedAt: now, UpdatedAt: now, LLMRoute: "proxy"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for rt.snapshot().BypassedSessions < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // more scans must not count it again
	if n := rt.snapshot().BypassedSessions; n != 1 {
		t.Fatalf("bypassed = %d\n%s", n, h.auditText())
	}
	if !strings.Contains(h.auditText(), "llm_proxy_bypassed sandbox=acp-s1 session=s1") {
		t.Errorf("audit = %s", h.auditText())
	}
	rt.runnerConfig().OnBypass("session-x", "curl exit 7")
	if n := rt.snapshot().BypassedSessions; n != 2 {
		t.Errorf("bypassed = %d after the runner's", n)
	}
}

// `orch service install` writes the LLM proxy env into the plist as flags,
// because launchd does not pass the shell's environment on.
func TestLLMProxyServiceArgs(t *testing.T) {
	env := map[string]string{
		"WORKINGMAN_LLM_PROXY":                "1",
		"WORKINGMAN_LLM_PROXY_CREDENTIAL_REF": "op://workingman-okta/LLM gateway/credential",
		"WORKINGMAN_CAPSULE_ENDPOINT":         "https://agents.capsule.security",
	}
	get := func(k string) string { return env[k] }
	got := llmProxyServiceArgs(get, nil)
	want := []string{"--llm-proxy", "--llm-proxy-credential-ref", "op://workingman-okta/LLM gateway/credential", "--capsule-endpoint", "https://agents.capsule.security"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("args = %q", got)
	}
	// A passthrough flag wins over the env.
	got = llmProxyServiceArgs(get, []string{"--capsule-endpoint=https://other"})
	if strings.Contains(strings.Join(got, " "), "capsule.security") {
		t.Errorf("args = %q", got)
	}
	if got := llmProxyServiceArgs(func(string) string { return "" }, nil); got != nil {
		t.Errorf("off: %q", got)
	}
	// --llm-proxy given after "--" picks the env settings up too.
	delete(env, "WORKINGMAN_LLM_PROXY")
	if got := llmProxyServiceArgs(get, []string{"--llm-proxy"}); len(got) != 4 || got[0] != "--llm-proxy-credential-ref" {
		t.Errorf("passthrough --llm-proxy: %q", got)
	}

	home := t.TempDir()
	t.Setenv("WORKINGMAN_LLM_PROXY", "1")
	t.Setenv("WORKINGMAN_LLM_PROXY_CREDENTIAL_REF", "env:LLM_KEY")
	var out, errb bytes.Buffer
	code := serviceMain([]string{"install", "--root", "/r"}, &out, &errb, "darwin",
		func() (string, error) { return home, nil }, func() (string, error) { return "/bin/orch", nil }, 501,
		func(...string) ([]byte, error) { return nil, nil })
	if code != 0 {
		t.Fatalf("install = %d: %s", code, errb.String())
	}
	b, _ := os.ReadFile(filepath.Join(home, "Library", "LaunchAgents", "com.workingman.orch.plist"))
	for _, w := range []string{"<string>--llm-proxy</string>", "<string>--llm-proxy-credential-ref</string>", "<string>env:LLM_KEY</string>"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("plist missing %s", w)
		}
	}
}

func TestDefaultKeyPathUnderWorkingman(t *testing.T) {
	p, err := llmproxy.DefaultKeyPath()
	if err != nil || !strings.HasSuffix(p, filepath.Join(".workingman", "llm-proxy", "key")) {
		t.Errorf("%q %v", p, err)
	}
}
