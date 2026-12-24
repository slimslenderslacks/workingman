package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// gateSession is a stub session that ends with err when finished.
type gateSession struct {
	name string
	done chan struct{}
	once sync.Once
	err  error
}

func (s *gateSession) Name() string { return s.name }
func (s *gateSession) Wait(ctx context.Context) error {
	select {
	case <-s.done:
		return s.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *gateSession) Close() error { s.once.Do(func() { close(s.done) }); return nil }

// finish ends the session with err, standing in for the agent exiting.
func (s *gateSession) finish(err error) { s.once.Do(func() { s.err = err; close(s.done) }) }

// gateLauncher records every launch and hands out gateSessions.
type gateLauncher struct {
	mu       sync.Mutex
	specs    []agent.Spec
	sessions []*gateSession
}

func (l *gateLauncher) Launch(_ context.Context, spec agent.Spec) (agent.Session, error) {
	s := &gateSession{name: spec.Name, done: make(chan struct{})}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.specs = append(l.specs, spec)
	l.sessions = append(l.sessions, s)
	return s, nil
}

// launches are the specs launched for the kind named kind, in order.
func (l *gateLauncher) launches(kind string) []agent.Spec {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []agent.Spec
	for _, s := range l.specs {
		if s.Kind.String() == kind {
			out = append(out, s)
		}
	}
	return out
}

// last is the latest session launched for kind.
func (l *gateLauncher) last(t *testing.T, kind string) *gateSession {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.specs) - 1; i >= 0; i-- {
		if l.specs[i].Kind.String() == kind {
			return l.sessions[i]
		}
	}
	t.Fatalf("no %s session was launched", kind)
	return nil
}

func (l *gateLauncher) closeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.sessions {
		s.Close()
	}
}

const gateTemplate = "Review {{.TaskName}} in {{.Workspace}}; write {{.GateResultPath}}.\n"

// gateFixture is a daemon whose runner launches every kind over ACP into a
// gateLauncher, with declared task-gate kinds scan, lint and broken (a
// kind whose template is missing), and a working project whose task api has
// just been reported at success.
type gateFixture struct {
	d           *Daemon
	l           *gateLauncher
	buf         *safeBuf
	ended       chan string
	projectPath string
	taskPath    string
	p           *project.Project
}

func newGateFixture(t *testing.T, gates []string, seed task.Task) *gateFixture {
	t.Helper()
	promptsDir, agentsDir := t.TempDir(), t.TempDir()
	prompts.WriteTestFiles(t, promptsDir, map[string]string{"gate.tmpl": gateTemplate})
	prompts.WriteTestFiles(t, agentsDir, map[string]string{
		"scan.yaml":   "name: scan\nshape: task-gate\nprompt: gate\nextra:\n  severity: high\n",
		"lint.yaml":   "name: lint\nshape: task-gate\nprompt: gate\nmcp:\n  servers: [post-office, linters]\n",
		"broken.yaml": "name: broken\nshape: task-gate\nprompt: no-such-template\n",
	})
	buf := &safeBuf{}
	a := audit.New(buf)
	l := &gateLauncher{}
	ended := make(chan string, 64)
	d, err := newDaemon(t, []string{t.TempDir()}, a, WithRunner(&runner.Runner{
		Workspaces:        workspace.NewStub(t.TempDir()),
		Launcher:          l,
		AcpLauncher:       l,
		Audit:             a,
		Kit:               "kit-ref",
		SessionsRoot:      t.TempDir(),
		MCPGatewayURL:     "http://gateway.test",
		MCPGatewayServers: []string{"github"},
	}),
		WithPrompts(PromptsConfig{Dirs: []string{promptsDir}}),
		WithDeclaredKinds(DeclaredKindsConfig{Dir: agentsDir}),
		withSessionEndDone(func(key string) { ended <- key }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		l.closeAll()
		d.endHandlers()
		_ = d.watcher.Close()
		agent.UseRegistry(nil)
	})

	dir := filepath.Join(t.TempDir(), "stream")
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(dir, project.FileName)
	p := &project.Project{
		Description: "gated",
		Branch:      "feat/gated",
		Status:      project.StatusWorking,
		Repos:       []project.Repo{{Org: "docker", Name: "gateway"}},
		Pipeline:    &project.Pipeline{TaskGates: gates},
	}
	if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	taskPath := filepath.Join(dir, "tasks", "api.yaml")
	seed.Name = "api"
	if seed.Status == "" {
		seed.Status = task.StatusSuccess
	}
	mustSaveTask(t, taskPath, &seed)
	return &gateFixture{d: d, l: l, buf: buf, ended: ended, projectPath: projectPath, taskPath: taskPath, p: p}
}

// taskEnds runs the task agent's session end, holding the token its dispatch
// took.
func (f *gateFixture) taskEnds() {
	f.d.takeToken(f.taskPath)
	f.d.afterTaskSession(f.projectPath, f.taskPath, f.p)
}

// gateEnds writes the gate's result file (none when result is empty) and ends
// its latest session with err, waiting for its end callback to return.
func (f *gateFixture) gateEnds(t *testing.T, kind, result string, err error) {
	t.Helper()
	if result != "" {
		if werr := os.WriteFile(runner.GateResultPath(f.projectPath, "api", kind), []byte(result), 0o644); werr != nil {
			t.Fatal(werr)
		}
	}
	f.l.last(t, kind).finish(err)
	key := gateSessionKey(f.projectPath, "api", kind)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case k := <-f.ended:
			if k == key {
				return
			}
		case <-deadline:
			t.Fatalf("gate %s session end never settled:\n%s", kind, f.buf.String())
		}
	}
}

func (f *gateFixture) task(t *testing.T) *task.Task {
	t.Helper()
	tk, err := task.Load(f.taskPath)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func (f *gateFixture) project(t *testing.T) *project.Project {
	t.Helper()
	p, err := project.Load(f.projectPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// workspaces are the --workspace values of a launch's acp-wrapper argv.
func workspaces(cmd []string) []string {
	var out []string
	for i := 0; i+1 < len(cmd); i++ {
		if cmd[i] == "--workspace" {
			out = append(out, cmd[i+1])
		}
	}
	return out
}

func flagValues(cmd []string, flag string) []string {
	var out []string
	for i := 0; i+1 < len(cmd); i++ {
		if cmd[i] == flag {
			out = append(out, cmd[i+1])
		}
	}
	return out
}

// gateEventually polls cond for up to five seconds: a scheduling pass the
// watcher or a session end starts may launch on a goroutine of its own.
func gateEventually(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// Gates run in order, one at a time, holding the task's token; once they all
// pass the token is released and the task's integration starts.
func TestTaskGatesPass(t *testing.T) {
	f := newGateFixture(t, []string{"scan", "lint"}, task.Task{
		Gates: []task.Gate{{Kind: "scan", Result: task.GateFail, Summary: "old", Findings: "old findings"}},
	})
	f.taskEnds()

	specs := f.l.launches("scan")
	if len(specs) != 1 || len(f.l.launches("lint")) != 0 {
		t.Fatalf("launches after success: review %d, lint %d\n%s", len(specs), len(f.l.launches("lint")), f.buf.String())
	}
	cmd := specs[0].Command
	ws := workspaces(cmd)
	orchDir := filepath.Dir(f.projectPath)
	if len(ws) != 2 || !strings.HasSuffix(ws[0], runner.ReadOnlySuffix) || ws[1] != orchDir {
		t.Errorf("gate workspaces = %v, want [<workspace>:ro %s]", ws, orchDir)
	}
	if got := flagValues(cmd, "--sandbox"); len(got) != 1 || got[0] != "stream-api-scan" {
		t.Errorf("gate sandbox = %v", got)
	}
	if got := flagValues(cmd, "--mcp-server"); !slices.Equal(got, []string{"post-office"}) {
		t.Errorf("gate mcp servers = %v, want only post-office (never the default set)", got)
	}
	if got := flagValues(cmd, "--policy"); len(got) != 0 {
		t.Errorf("gate policies = %v, want none", got)
	}
	if slices.Contains(cmd, "--mcp-dynamic") || slices.Contains(cmd, "--persistent") {
		t.Errorf("gate argv asks for a dynamic gateway or persistence: %v", cmd)
	}
	instr, err := os.ReadFile(filepath.Join(strings.TrimSuffix(ws[0], runner.ReadOnlySuffix), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := runner.GateResultPath(f.projectPath, "api", "scan"); !strings.Contains(string(instr), want) {
		t.Errorf("gate instructions do not name the result file %s:\n%s", want, instr)
	}

	tk := f.task(t)
	if len(tk.Gates) != 2 || tk.Gates[0].Result != task.GateRunning || tk.Gates[0].Prompt == "" ||
		tk.Gates[0].Findings != "" || tk.Gates[1].Result != task.GatePending {
		t.Fatalf("gates after launch = %+v", tk.Gates)
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use while gating = %d, want 1 (the gate holds the task's)", n)
	}

	f.gateEnds(t, "scan", "result: pass\nsummary: fine\n", nil)
	if n := len(f.l.launches("lint")); n != 1 {
		t.Fatalf("lint launches after scan passed = %d\n%s", n, f.buf.String())
	}
	if got := f.l.launches("lint")[0].Command; !slices.Equal(flagValues(got, "--mcp-server"), []string{"post-office", "linters"}) {
		t.Errorf("lint mcp servers = %v", flagValues(got, "--mcp-server"))
	}
	if n := len(f.l.launches(agent.CommitAgent.String())); n != 0 {
		t.Fatalf("commit agent started with a gate still pending")
	}
	if g := f.task(t).Gate("scan"); g == nil || g.Result != task.GatePass || g.Prompt == "" || g.At == nil {
		t.Errorf("scan entry after pass = %+v", g)
	}

	f.gateEnds(t, "lint", "result: pass\n", nil)
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use after the last gate = %d, want 0", n)
	}
	if !gateEventually(func() bool { return len(f.l.launches(agent.CommitAgent.String())) == 1 }) {
		t.Errorf("commit agent launches after every gate passed = %d, want 1\n%s", len(f.l.launches(agent.CommitAgent.String())), f.buf.String())
	}
	if !f.task(t).GatesPassed([]string{"scan", "lint"}) {
		t.Errorf("gates = %+v, want all pass", f.task(t).Gates)
	}
	if len(auditLines(f.buf, "task_gates_passed")) != 1 {
		t.Errorf("no task_gates_passed event:\n%s", f.buf.String())
	}
}

// A fail is the task's normal retry: one attempt spent, findings kept for the
// next attempt's prompt, the task out of the commit queue, relaunched.
func TestTaskGateFailRetries(t *testing.T) {
	now := time.Now()
	f := newGateFixture(t, []string{"scan"}, task.Task{SucceededAt: &now})
	f.taskEnds()
	f.gateEnds(t, "scan", "result: fail\nsummary: logs the token\nfindings: |\n  handler.go:42 logs it\n", nil)

	tk := f.task(t)
	if tk.Attempts != 1 || tk.FailureReason != "" || tk.SucceededAt != nil {
		t.Errorf("task after gate fail: attempts %d, failure_reason %q, succeeded_at %v", tk.Attempts, tk.FailureReason, tk.SucceededAt)
	}
	if tk.Status != task.StatusRunning {
		t.Errorf("status = %s, want running (the retry was dispatched)", tk.Status)
	}
	g := tk.Gate("scan")
	if g == nil || g.Result != task.GateFail || g.Summary != "logs the token" || !strings.Contains(g.Findings, "handler.go:42") {
		t.Errorf("scan entry = %+v", g)
	}
	retries := f.l.launches(agent.TaskAgent.String())
	if len(retries) != 1 {
		t.Fatalf("task relaunches = %d, want 1\n%s", len(retries), f.buf.String())
	}
	instr, err := os.ReadFile(filepath.Join(strings.TrimSuffix(workspaces(retries[0].Command)[0], runner.ReadOnlySuffix), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(instr), "gate `scan` failed your last attempt") || !strings.Contains(string(instr), "handler.go:42") {
		t.Errorf("retry instructions miss the gate's findings:\n%s", instr)
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use = %d, want 1 (the retry's)", n)
	}
	if line := auditLines(f.buf, "gate_failed"); len(line) != 1 {
		t.Errorf("gate_failed events = %v", line)
	}

	// The retry's success resets the gates, dropping the findings, and runs
	// them again.
	f.d.releaseToken(f.taskPath)
	mustSaveTask(t, f.taskPath, func() *task.Task { c := f.task(t); c.Status = task.StatusSuccess; return c }())
	f.taskEnds()
	if g := f.task(t).Gate("scan"); g == nil || g.Result != task.GateRunning || g.Findings != "" || g.Summary != "" {
		t.Errorf("scan entry on the retry's success = %+v", g)
	}
	if n := len(f.l.launches("scan")); n != 2 {
		t.Errorf("scan launches = %d, want 2", n)
	}
}

// A fail on the last attempt blocks the project with a reason naming the
// gate.
func TestTaskGateFailBudgetSpent(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{Attempts: task.MaxAttempts})
	f.taskEnds()
	f.gateEnds(t, "scan", "result: fail\nsummary: no tests\n", nil)

	p := f.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "gate scan failed: no tests") {
		t.Errorf("project = %s %q", p.Status, p.BlockedReason)
	}
	if tk := f.task(t); tk.Status != task.StatusFailed || tk.Gate("scan").Result != task.GateFail {
		t.Errorf("task = %s %+v", tk.Status, tk.Gates)
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use = %d, want 0", n)
	}
}

// A block blocks the project with the gate's reason; the task stays at
// success, held at the gate.
func TestTaskGateBlock(t *testing.T) {
	f := newGateFixture(t, []string{"scan", "lint"}, task.Task{})
	f.taskEnds()
	f.gateEnds(t, "scan", "result: block\nsummary: needs a human decision on the CSP change\n", nil)

	p := f.project(t)
	if want := "gate scan blocked task api: needs a human decision on the CSP change"; p.Status != project.StatusBlocked || p.BlockedReason != want {
		t.Errorf("project = %s %q, want blocked %q", p.Status, p.BlockedReason, want)
	}
	tk := f.task(t)
	if tk.Status != task.StatusSuccess || tk.Attempts != 0 {
		t.Errorf("task = %s attempts %d, want success 0", tk.Status, tk.Attempts)
	}
	if g := tk.Gate("scan"); g == nil || g.Result != task.GateBlock || g.Summary == "" {
		t.Errorf("scan entry = %+v", g)
	}
	if n := len(f.l.launches("lint")); n != 0 {
		t.Errorf("lint ran after scan blocked")
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use = %d, want 0", n)
	}
}

// A gate that ends without its result file failed, the same as a task agent
// that ends at running.
func TestTaskGateMissingResult(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{})
	f.taskEnds()
	f.gateEnds(t, "scan", "", nil)

	tk := f.task(t)
	g := tk.Gate("scan")
	if g == nil || g.Result != task.GateFail || !strings.Contains(g.Summary, "without writing its result file") {
		t.Errorf("scan entry = %+v", g)
	}
	if tk.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", tk.Attempts)
	}

	// An unreadable result file is a fail too.
	f2 := newGateFixture(t, []string{"scan"}, task.Task{})
	f2.taskEnds()
	f2.gateEnds(t, "scan", "result: maybe\n", nil)
	if g := f2.task(t).Gate("scan"); g == nil || g.Result != task.GateFail || !strings.Contains(g.Summary, "unreadable result file") {
		t.Errorf("scan entry for a bad result = %+v", g)
	}
}

// A previous run's result file is never read as this run's verdict.
func TestTaskGateStaleResultRemoved(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{})
	stale := runner.GateResultPath(f.projectPath, "api", "scan")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("result: pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.taskEnds()
	f.gateEnds(t, "scan", "", nil)
	if g := f.task(t).Gate("scan"); g == nil || g.Result != task.GateFail {
		t.Errorf("scan entry = %+v, want fail (the stale pass was removed at launch)", g)
	}
}

// A broken sandbox is no verdict: no attempt is spent, the gate runs once
// more, and a second break blocks the project.
func TestTaskGateInfraRetry(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{})
	f.taskEnds()
	f.gateEnds(t, "scan", "", errors.New("sandbox create failed"))

	if n := len(f.l.launches("scan")); n != 2 {
		t.Fatalf("scan launches after an infra failure = %d, want 2\n%s", n, f.buf.String())
	}
	tk := f.task(t)
	if tk.Attempts != 0 || tk.Status != task.StatusSuccess || tk.Gate("scan").Result != task.GateRunning {
		t.Errorf("task after one infra failure = %s attempts %d gates %+v", tk.Status, tk.Attempts, tk.Gates)
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use = %d, want 1", n)
	}

	// The retry passes: the run carries on as if nothing broke.
	f.gateEnds(t, "scan", "result: pass\n", nil)
	if g := f.task(t).Gate("scan"); g.Result != task.GatePass {
		t.Errorf("scan entry = %+v", g)
	}

	// Two breaks in a row block.
	f2 := newGateFixture(t, []string{"scan"}, task.Task{})
	f2.taskEnds()
	f2.gateEnds(t, "scan", "", errors.New("sandbox create failed"))
	f2.gateEnds(t, "scan", "", errors.New("sandbox create failed again"))
	p := f2.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "gate scan could not run on task \"api\"") ||
		!strings.Contains(p.BlockedReason, "again") {
		t.Errorf("project = %s %q", p.Status, p.BlockedReason)
	}
	tk = f2.task(t)
	if tk.Attempts != 0 || tk.Gate("scan").Result != task.GatePending {
		t.Errorf("task after two infra failures = attempts %d gates %+v", tk.Attempts, tk.Gates)
	}
	if n := f2.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use = %d, want 0", n)
	}
}

// A gate the pipeline names but that is missing, or whose file is invalid,
// blocks the project before any gate runs; it is never skipped.
func TestTaskGateMissingKind(t *testing.T) {
	for _, tc := range []struct{ name, kind, want string }{
		{"missing", "nope", "no declared kind"},
		{"invalid", "broken", "no-such-template"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(t, []string{"scan", tc.kind}, task.Task{})
			f.taskEnds()
			p := f.project(t)
			if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "task gate "+tc.kind+" of task \"api\" cannot run") ||
				!strings.Contains(p.BlockedReason, tc.want) {
				t.Errorf("project = %s %q", p.Status, p.BlockedReason)
			}
			if n := len(f.l.launches("scan")); n != 0 {
				t.Errorf("scan ran beside an unusable gate")
			}
			if n := len(f.l.launches(agent.CommitAgent.String())); n != 0 {
				t.Errorf("the task was integrated past an unusable gate")
			}
			if n := f.d.tokensInUse(); n != 0 {
				t.Errorf("tokens in use = %d, want 0", n)
			}
		})
	}
}

// A project without task gates queues a successful task exactly as before.
func TestNoTaskGatesQueuesDirectly(t *testing.T) {
	f := newGateFixture(t, nil, task.Task{})
	f.taskEnds()
	if !gateEventually(func() bool { return len(f.l.launches(agent.CommitAgent.String())) == 1 }) {
		t.Errorf("commit agent launches = %d, want 1\n%s", len(f.l.launches(agent.CommitAgent.String())), f.buf.String())
	}
	if len(f.task(t).Gates) != 0 {
		t.Errorf("gates written for an ungated project: %+v", f.task(t).Gates)
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use = %d, want 0", n)
	}
}

// The gate session key keeps the task's slot marker, so it splits back into
// the project path and counts as the task's work.
func TestGateSessionKey(t *testing.T) {
	key := gateSessionKey("/o/s/project.yaml", "api", "security-review")
	path, marker := splitSessionKey(key)
	if path != "/o/s/project.yaml" || marker != "task:api:security-review" || !runsAlongsidePlanning(marker) {
		t.Errorf("splitSessionKey(%q) = %q, %q", key, path, marker)
	}
}
