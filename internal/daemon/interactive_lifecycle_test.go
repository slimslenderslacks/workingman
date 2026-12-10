package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lifecycleLog records a daemon's `sandbox lifecycle:` lines.
type lifecycleLog struct {
	mu    sync.Mutex
	lines []string
}

func recordDaemonLifecycle(d *Daemon) *lifecycleLog {
	l := &lifecycleLog{}
	d.lifecycleLogf = func(format string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, fmt.Sprintf(format, args...))
	}
	return l
}

func (l *lifecycleLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// with returns the first line holding every one of fields, "" when none.
func (l *lifecycleLog) with(fields ...string) string {
	for _, line := range l.all() {
		ok := true
		for _, f := range fields {
			ok = ok && strings.Contains(line+" ", " "+f+" ")
		}
		if ok {
			return line
		}
	}
	return ""
}

// A concierge request is traced from its pickup, on the executor's clock,
// under one id through the runner's phases, to the tab and the attach
// handoff; the total counts from the pickup.
func TestConciergeRequestLifecycle(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	l := recordDaemonLifecycle(e.d)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	e.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Millisecond)
		return now
	}
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	if res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws)); res.Status != conciergeOpened {
		t.Fatalf("result = %+v", res)
	}
	lines := l.all()
	if len(lines) == 0 || !strings.Contains(lines[0], "event=begin") || !strings.Contains(lines[0], "kind=concierge") {
		t.Fatalf("first line is not the pickup: %v", lines)
	}
	id := strings.Fields(lines[0])[2]
	for _, want := range [][]string{
		{"event=mark", "phase=request_checked"},
		{"event=phase", "phase=request_validate", "outcome=ok"},
		{"event=phase", "phase=git_identity"},
		{"event=mark", "phase=tab_visible", "sandbox=ix-demo"},
		{"event=cmd", "phase=sbx:create", "in=sandbox_create", "outcome=ok"},
		{"event=phase", "phase=sandbox_ensure", "outcome=ok"},
		{"event=mark", "phase=attach_handed"},
		{"event=end", "phase=total", "outcome=ok"},
	} {
		if l.with(append([]string{id}, want...)...) == "" {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	ends := 0
	for _, line := range lines {
		if !strings.Contains(line, " "+id+" ") {
			t.Errorf("line not under %s: %s", id, line)
		}
		if strings.Contains(line, "event=end") {
			ends++
		}
	}
	if ends != 1 {
		t.Errorf("%d end lines, want 1", ends)
	}
	t.Logf("lifecycle lines:\n%s", strings.Join(lines, "\n"))
}

// A request turned down before the launch ends its trace with the reason.
func TestConciergeRejectedRequestLifecycle(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	l := recordDaemonLifecycle(e.d)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	if res := submit(t, e, "req_1", reqYAML("req_1", "Bad_Name", ws)); res.Status != conciergeRejected {
		t.Fatalf("result = %+v", res)
	}
	end := l.with("event=end", "kind=concierge")
	if !strings.Contains(end, "outcome=error") || !strings.Contains(end, `error="rejected: `) {
		t.Fatalf("end = %q in %v", end, l.all())
	}
	if l.with("phase=tab_open") != "" {
		t.Errorf("a rejected request opened a tab: %v", l.all())
	}
}

// A task dispatch is traced from dispatch: the worktree prep, the runner's
// phases and the daemon registering the session, under one id.
func TestTaskDispatchLifecycle(t *testing.T) {
	d, buf := concurrencyTestDaemon(t, newGatedManager())
	l := recordDaemonLifecycle(d)
	runDaemon(t, d, buf)
	dir := filepath.Join(d.roots[0], "alpha")
	if err := mkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	if ok, snap := waitFor(t, buf, "path="+dir); !ok {
		t.Fatalf("daemon never watched %s:\n%s", dir, snap)
	}
	seedWorkingProject(t, dir, "feat", "one")
	if ok, snap := waitForWithin(t, buf, "name=task-one", 2*time.Second); !ok {
		t.Fatalf("task never dispatched:\n%s", snap)
	}
	var tracked string
	for deadline := time.Now().Add(2 * time.Second); tracked == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		tracked = l.with("kind=task", "event=mark", "phase=session_tracked")
	}
	if tracked == "" {
		t.Fatalf("session_tracked never marked:\n%s", strings.Join(l.all(), "\n"))
	}
	id := strings.Fields(tracked)[2]
	for _, want := range [][]string{
		{"event=begin"},
		{"event=phase", "phase=worktree_prep", "outcome=ok"},
		{"event=phase", "phase=workspace_resolve", "outcome=ok"},
		{"event=phase", "phase=instructions_write", "outcome=ok"},
		// No acp-wrapper on this (terminal-tab) path: the runner ends it.
		{"event=end", "phase=total", "outcome=ok"},
	} {
		if l.with(append([]string{id}, want...)...) == "" {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(l.all(), "\n"))
		}
	}
}
