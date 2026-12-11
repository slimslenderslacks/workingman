package acpwrapper

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/policy"
)

// testTrace is a trace on a clock advancing 5ms per read, recording its lines.
func testTrace(id string) (*lifecycle.Trace, *[]string) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var lines []string
	var mu sync.Mutex // phases may run concurrently (preflight)
	tr := lifecycle.Resume(lifecycle.Options{ID: id, Kind: "task", Sandbox: "acp-s",
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(5 * time.Millisecond)
			return now
		},
		Logf: func(f string, a ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(f, a...))
		}})
	return tr, &lines
}

func hasLine(lines []string, fields ...string) bool {
	for _, l := range lines {
		ok := true
		for _, f := range fields {
			ok = ok && strings.Contains(l+" ", " "+f+" ")
		}
		if ok {
			return true
		}
	}
	return false
}

// Creating a sandbox logs its phases and each sbx command on the trace the
// context carries, failures included.
func TestEnsureSandboxLogsLifecycle(t *testing.T) {
	f := &fakeSbx{lsOutput: `{"sandboxes":[]}`}
	c := Config{SandboxName: "acp-s", KitPath: "/kits/acp", SbxPath: "sbx", Workspaces: []string{"/repo"},
		Policies: []policy.Rule{{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "api.github.com"}}}
	tr, lines := testTrace("lc-1")
	run := commandFunc(tr.Run(f.run))
	if _, err := ensureSandbox(lifecycle.With(context.Background(), tr), run, c); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"id=lc-1", "event=cmd", "phase=sbx:ls", "in=sandbox_list", "outcome=ok"},
		{"event=phase", "phase=sandbox_list", "outcome=ok"},
		{"event=phase", "phase=gateway_prepare"},
		{"event=cmd", "phase=sbx:create", "in=sandbox_create"},
		{"event=phase", "phase=sandbox_create", "outcome=ok"},
		{"event=cmd", "phase=sbx:policy:allow", "in=policy_apply"},
		{"event=phase", "phase=policy_apply", "outcome=ok"},
		{"event=phase", "phase=extra_ca_install", "outcome=ok"},
		{"event=phase", "phase=gateway_save"},
	} {
		if !hasLine(*lines, want...) {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(*lines, "\n"))
		}
	}

	f = &fakeSbx{lsOutput: `{"sandboxes":[]}`, failCmd: "create"}
	tr, lines = testTrace("lc-2")
	if _, err := ensureSandbox(lifecycle.With(context.Background(), tr), commandFunc(tr.Run(f.run)), c); err == nil {
		t.Fatal("want the create error")
	}
	if !hasLine(*lines, "event=phase", "phase=sandbox_create", "outcome=error") {
		t.Errorf("failed create not logged:\n%s", strings.Join(*lines, "\n"))
	}
	if hasLine(*lines, "phase=policy_apply") {
		t.Errorf("phases logged after the failure:\n%s", strings.Join(*lines, "\n"))
	}

	// A reused sandbox logs the reuse phases, not a create.
	f = &fakeSbx{lsOutput: `{"sandboxes":[{"name":"acp-s","workspaces":["/repo"]}]}`}
	tr, lines = testTrace("lc-3")
	if _, err := ensureSandbox(lifecycle.With(context.Background(), tr), commandFunc(tr.Run(f.run)), c); err != nil {
		t.Fatal(err)
	}
	if !hasLine(*lines, "phase=policy_reapply") || hasLine(*lines, "phase=sandbox_create") {
		t.Errorf("reuse lines:\n%s", strings.Join(*lines, "\n"))
	}
}

// The daemon's trace is resumed under its id and start, and its lines are
// appended to LifecycleLog; without an id the wrapper begins its own.
func TestLifecycleTraceResumesIntoLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "daemon.log")
	if err := os.WriteFile(logPath, []byte("orch earlier line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-2 * time.Second)
	c := Config{SessionID: "s", SandboxName: "acp-s", Kind: "task", LifecycleID: "lc-daemon", LifecycleStart: start, LifecycleLog: logPath}
	tr, done := c.lifecycleTrace()
	tr.Mark("agent_ready")
	tr.End(nil)
	done()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 || lines[0] != "orch earlier line" {
		t.Fatalf("daemon.log = %q", raw)
	}
	for _, l := range lines[1:] {
		if !strings.HasPrefix(l, "acp-wrapper ") || !strings.Contains(l, lifecycle.Prefix+" id=lc-daemon kind=task sandbox=acp-s ") {
			t.Errorf("line = %q", l)
		}
	}
	if strings.Contains(string(raw), "event=begin") {
		t.Error("a resumed trace must not begin again")
	}
	var ms int
	if _, err := fmt.Sscanf(lines[1][strings.Index(lines[1], "duration_ms="):], "duration_ms=%d", &ms); err != nil || ms < 2000 {
		t.Errorf("agent_ready not counted from the daemon's start: %q", lines[1])
	}

	var own []string
	c = Config{SessionID: "s", SandboxName: "acp-s", Kind: "task", lifecycleLogf: func(f string, a ...any) { own = append(own, fmt.Sprintf(f, a...)) }}
	tr, done = c.lifecycleTrace()
	done()
	if len(own) != 1 || !strings.Contains(own[0], "event=begin") || !strings.HasPrefix(tr.ID(), "lc-") {
		t.Errorf("own trace lines = %v", own)
	}
}
