package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// WithLLMProxyStats puts llm_proxy in every daemon snapshot, redacted like
// the rest; without it there is no llm_proxy key at all. Each ACP session
// carries the LLM route acp-wrapper recorded.
func TestSnapshotLLMProxy(t *testing.T) {
	root := writeFixtureRoot(t)
	sessRoot := t.TempDir()
	r := &runner.Runner{AcpLauncher: stubLauncher{}, SessionsRoot: sessRoot}

	off, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), WithRunner(r))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = off.watcher.Close() })
	b, _ := json.Marshal(off.Snapshot())
	if strings.Contains(string(b), `"llm_proxy"`) {
		t.Errorf("llm_proxy without WithLLMProxyStats: %s", b)
	}

	stats := func() *LLMProxySnapshot {
		return &LLMProxySnapshot{
			Enabled: true, Listen: "127.0.0.1:7079", Upstream: "https://llm.es.atko.services", UpstreamStatus: "ok",
			CredentialRef: "env:K", Fallback: "gateway", RequestsTotal: 3,
			RequestsByStatus: map[string]uint64{"200": 3}, DroppedTotal: map[string]uint64{},
			Capsule:          CapsuleSnapshot{Enabled: false, DisabledReason: "capsule: endpoint set but token=sk-abcdefghijklmnopqrstuv"},
			BypassedSessions: 1,
		}
	}
	d, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), WithRunner(r), WithLLMProxyStats(stats))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.ctx = ctx
	t.Cleanup(func() { _ = d.watcher.Close() })

	alpha := filepath.Join(root, "alpha", "project.yaml")
	if err := (session.Store{Root: sessRoot}).Write(session.Session{
		ID: "task-alpha-build-1", SandboxName: "alpha-build", Status: session.StatusRunning,
		CreatedAt: time.Now(), ProjectPath: alpha, Kind: "task", LLMRoute: "gateway", LLMProxyBypassed: "curl exit 7",
	}); err != nil {
		t.Fatal(err)
	}
	d.trackSession(alpha, newStubSession("task-alpha-build-1"), agent.TaskAgent, "build", nil)

	s := d.Snapshot()
	if s.LLMProxy == nil || !s.LLMProxy.Enabled || s.LLMProxy.RequestsTotal != 3 || s.LLMProxy.BypassedSessions != 1 {
		t.Fatalf("llm_proxy = %+v", s.LLMProxy)
	}
	if strings.Contains(s.LLMProxy.Capsule.DisabledReason, "sk-abc") {
		t.Errorf("not redacted: %q", s.LLMProxy.Capsule.DisabledReason)
	}
	if len(s.Sessions) != 1 || s.Sessions[0].ACP.LLMRoute != "gateway" || s.Sessions[0].ACP.LLMProxyBypassed != "curl exit 7" {
		t.Errorf("sessions = %+v", s.Sessions)
	}
	b, _ = json.Marshal(s)
	for _, k := range []string{`"llm_proxy":{"enabled":true`, `"requests_by_status":{"200":3}`, `"bypassed_sessions":1`, `"llm_route":"gateway"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("snapshot JSON missing %s", k)
		}
	}
}
