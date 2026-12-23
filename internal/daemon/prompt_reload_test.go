package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// reloadEnv is a promptEnv with a prompt store over a temp override dir and
// the reload checker on a short poll.
type reloadEnv struct {
	*promptEnv
	store *prompts.Store
	dir   string
}

func newReloadEnv(t *testing.T, files map[string]string, opts ...Option) *reloadEnv {
	t.Helper()
	e := newPromptEnv(t, opts...)
	store, dir := prompts.NewTestStore(t, files)
	e.d.prompts.store = store
	e.d.promptReload.poll = 10 * time.Millisecond
	return &reloadEnv{promptEnv: e, store: store, dir: dir}
}

func (e *reloadEnv) begin() {
	e.start()
	e.d.beginPromptReload(e.d.ctx)
}

// edit rewrites an override file; the length changes too, so the stat pass
// sees it whatever the mtime granularity.
func (e *reloadEnv) edit(t *testing.T, files map[string]string) {
	t.Helper()
	prompts.WriteTestFiles(t, e.dir, files)
}

// launch renders kind's prompt into a fresh workspace, as a launch would, and
// tracks a session id under key with it: its session.json is running, idle
// and records the version. It returns the workspace and the version.
func (e *reloadEnv) launch(t *testing.T, key, id string, kind agent.Kind, keepData bool) (*stubSession, string, string) {
	t.Helper()
	ws := t.TempDir()
	data := prompts.Data{Kind: kind, Workspace: ws}
	r, err := e.store.Render(kind, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".orch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".orch", "instructions.md"), []byte(r.Text), 0o644); err != nil {
		t.Fatal(err)
	}
	e.idleSession(t, id, kind)
	if err := e.sessions.SetPromptVersion(id, r.ShortVersion()); err != nil {
		t.Fatal(err)
	}
	sp := runner.NewSessionPrompt(r)
	if keepData {
		sp.Data = &data
	}
	sess := newStubSession(id)
	e.d.sessionsMu.Lock()
	e.d.sessions[key] = sessionEntry{sess: sess, kind: kind, startedAt: time.Now(), config: runner.SessionConfig{Prompt: sp}}
	e.d.sessionsMu.Unlock()
	return sess, ws, r.ShortVersion()
}

func instructions(t *testing.T, ws string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(ws, ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (e *reloadEnv) version(t *testing.T, kind agent.Kind) string {
	t.Helper()
	v, err := e.store.Version(kind)
	if err != nil {
		t.Fatal(err)
	}
	return prompts.ShortVersion(v)
}

func TestReloadPolicy(t *testing.T) {
	cfg := prompts.Config{Reload: map[string]prompts.ReloadPolicy{
		"workingman": prompts.ReloadRestart,
		"task":       prompts.ReloadNotify,
	}}
	for _, c := range []struct {
		kind agent.Kind
		want prompts.ReloadPolicy
	}{
		{agent.WorkingmanAgent, prompts.ReloadRestart},
		{agent.StepUpAgent, prompts.ReloadNotify},
		{agent.ConciergeAgent, prompts.ReloadNotify},
		{agent.SleepyHeadAgent, prompts.ReloadNotify},
		{agent.WolfAgent, prompts.ReloadPin},
		// Ephemeral kinds keep what they launched with, whatever prompts.yaml says.
		{agent.TaskAgent, prompts.ReloadNextLaunch},
		{agent.PlanningAgent, prompts.ReloadNextLaunch},
		{agent.CommitAgent, prompts.ReloadNextLaunch},
	} {
		if got := reloadPolicy(cfg, c.kind); got != c.want {
			t.Errorf("reloadPolicy(%s) = %s, want %s", c.kind, got, c.want)
		}
	}
}

// A notify kind's instructions.md is rewritten with its launch data, its
// version recorded, and the reload turn delivered once the session is idle.
func TestPromptReloadNotifyQueuesTurnAtIdle(t *testing.T) {
	e := newReloadEnv(t, map[string]string{"sleepy-head.tmpl": "v1 {{.Workspace}}"})
	const id = "sleepy-head"
	_, ws, from := e.launch(t, sleepyHeadSessionKey, id, agent.SleepyHeadAgent, true)
	// Mid-turn: a client prompt without its answer.
	e.appendLog(t, id, promptLine(2))
	e.begin()

	e.edit(t, map[string]string{"sleepy-head.tmpl": "version two {{.Workspace}}"})
	to := e.version(t, agent.SleepyHeadAgent)
	if to == from {
		t.Fatal("the edit did not change the version")
	}
	e.waitAudit(t, "prompt_reloaded", "session="+id, "from="+from, "to="+to, "policy=notify")
	if got := instructions(t, ws); got != "version two "+ws {
		t.Errorf("instructions.md = %q", got)
	}
	if rec, _ := e.sessions.Read(id); rec.PromptVersion != to {
		t.Errorf("session.json prompt_version = %q, want %q", rec.PromptVersion, to)
	}
	if v := e.d.sessionPromptVersion(sleepyHeadSessionKey); v != to {
		t.Errorf("tracked prompt version = %q, want %q", v, to)
	}
	entries, _ := os.ReadDir(filepath.Join(ws, ".orch"))
	if len(entries) != 1 {
		t.Errorf(".orch holds %d entries, want instructions.md alone (no temp file left)", len(entries))
	}

	// Never during a turn.
	time.Sleep(80 * time.Millisecond)
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Fatalf("reload turn sent mid-turn: %q", asks)
	}
	e.appendLog(t, id, answerLine(2))
	want := promptReloadText(from, to)
	waitUntil(t, "reload turn", func() bool { asks, _ := e.conv.state(); return len(asks) == 1 })
	if asks, _ := e.conv.state(); asks[0] != want {
		t.Errorf("turn = %q, want %q", asks[0], want)
	}
	if !strings.Contains(want, "Re-read .orch/instructions.md") {
		t.Errorf("reload text = %q", want)
	}
	e.waitAudit(t, "prompt_reload_sent", "target="+id)
	if n := e.promptCount(t, id); n != 2 {
		t.Errorf("prompt_count = %d, want 2", n)
	}

	// Nothing more while nothing changes.
	time.Sleep(80 * time.Millisecond)
	if asks, _ := e.conv.state(); len(asks) != 1 {
		t.Errorf("asks = %q, want one reload turn", asks)
	}
	if n := strings.Count(e.buf.String(), "prompt_reloaded"); n != 1 {
		t.Errorf("prompt_reloaded logged %d times, want 1", n)
	}
}

// Step-Up and the workingman agent get the rewrite and the new version but
// no reload turn: the daemon's own turns into them carry the version.
func TestPromptReloadNoTurnForDrivenKinds(t *testing.T) {
	e := newReloadEnv(t, map[string]string{
		"step-up.tmpl":    "su1 {{.Workspace}}",
		"workingman.tmpl": "wm1 {{.Workspace}}",
	})
	_, suWS, suFrom := e.launch(t, stepUpSessionKey, "step-up-agent", agent.StepUpAgent, true)
	_, wmWS, wmFrom := e.launch(t, workingmanSessionKey, "workingman-agent", agent.WorkingmanAgent, true)
	if got := StepUpPromptFor(suFrom); !strings.Contains(got, "(version "+suFrom+")") || !strings.HasSuffix(got, stepUpPromptServe) {
		t.Errorf("StepUpPromptFor = %q", got)
	}
	e.begin()

	e.edit(t, map[string]string{"step-up.tmpl": "su2 changed {{.Workspace}}", "workingman.tmpl": "wm2 changed {{.Workspace}}"})
	suTo, wmTo := e.version(t, agent.StepUpAgent), e.version(t, agent.WorkingmanAgent)
	e.waitAudit(t, "prompt_reloaded", "session=step-up-agent", "from="+suFrom, "to="+suTo, "policy=notify")
	e.waitAudit(t, "prompt_reloaded", "session=workingman-agent", "from="+wmFrom, "to="+wmTo, "policy=notify")
	if got := instructions(t, suWS); got != "su2 changed "+suWS {
		t.Errorf("step-up instructions.md = %q", got)
	}
	if got := instructions(t, wmWS); got != "wm2 changed "+wmWS {
		t.Errorf("workingman instructions.md = %q", got)
	}
	time.Sleep(80 * time.Millisecond)
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Errorf("asks = %q, want no reload turn", asks)
	}
	if got := StepUpPromptFor(e.d.sessionPromptVersion(stepUpSessionKey)); !strings.HasPrefix(got, "Read .orch/instructions.md (version "+suTo+") if you have not read that version in this conversation.") {
		t.Errorf("step-up turn = %q", got)
	}
	if got := e.d.workingmanNudgePreamble(); got != promptVersionLine(wmTo)+" " {
		t.Errorf("workingman preamble = %q", got)
	}
}

// The wolf pins, and an ephemeral kind is never rewritten under a live
// session, even when prompts.yaml asks for notify.
func TestPromptReloadPinAndEphemeral(t *testing.T) {
	e := newReloadEnv(t, map[string]string{
		"wolf.tmpl":    "wolf1 {{.Workspace}}",
		"task.tmpl":    "task1 {{.Workspace}}",
		"prompts.yaml": "reload:\n  task: notify\n",
	})
	_, wolfWS, wolfFrom := e.launch(t, "key-wolf", "wolf-main", agent.WolfAgent, true)
	_, taskWS, taskFrom := e.launch(t, "key-task", "task-alpha", agent.TaskAgent, true)
	e.begin()

	e.edit(t, map[string]string{"wolf.tmpl": "wolf2 changed {{.Workspace}}", "task.tmpl": "task2 changed {{.Workspace}}"})
	if e.version(t, agent.WolfAgent) == wolfFrom || e.version(t, agent.TaskAgent) == taskFrom {
		t.Fatal("the edit did not change the versions")
	}
	time.Sleep(100 * time.Millisecond)
	if got := instructions(t, wolfWS); got != "wolf1 "+wolfWS {
		t.Errorf("wolf instructions.md = %q, want it pinned", got)
	}
	if got := instructions(t, taskWS); got != "task1 "+taskWS {
		t.Errorf("task instructions.md = %q, want it untouched", got)
	}
	if strings.Contains(e.buf.String(), "prompt_reload") {
		t.Errorf("reload audited:\n%s", e.buf.String())
	}
}

// A session whose launch data is unknown (adopted, not rebuilt) falls back to
// next-launch: logged once, nothing rewritten.
func TestPromptReloadSkippedWithoutData(t *testing.T) {
	e := newReloadEnv(t, map[string]string{"sleepy-head.tmpl": "v1 {{.Workspace}}"})
	_, ws, from := e.launch(t, sleepyHeadSessionKey, "sleepy-head", agent.SleepyHeadAgent, false)
	e.begin()

	e.edit(t, map[string]string{"sleepy-head.tmpl": "version two {{.Workspace}}"})
	to := e.version(t, agent.SleepyHeadAgent)
	e.waitAudit(t, "prompt_reload_skipped", "session=sleepy-head", "from="+from, "to="+to, "policy=notify", "launch data unknown")
	time.Sleep(80 * time.Millisecond)
	if n := strings.Count(e.buf.String(), "prompt_reload_skipped"); n != 1 {
		t.Errorf("prompt_reload_skipped logged %d times, want 1", n)
	}
	if got := instructions(t, ws); got != "v1 "+ws {
		t.Errorf("instructions.md = %q, want it untouched", got)
	}
	if rec, _ := e.sessions.Read("sleepy-head"); rec.PromptVersion != from {
		t.Errorf("prompt_version = %q, want the launch's %q", rec.PromptVersion, from)
	}
}

// restart closes the session at its next idle point, without a turn.
func TestPromptReloadRestartClosesAtIdle(t *testing.T) {
	e := newReloadEnv(t, map[string]string{
		"workingman.tmpl": "wm1 {{.Workspace}}",
		"prompts.yaml":    "reload:\n  workingman: restart\n",
	})
	const id = "workingman-agent"
	sess, ws, from := e.launch(t, workingmanSessionKey, id, agent.WorkingmanAgent, true)
	e.appendLog(t, id, promptLine(2)) // mid-turn
	e.begin()

	e.edit(t, map[string]string{"workingman.tmpl": "wm2 changed {{.Workspace}}"})
	to := e.version(t, agent.WorkingmanAgent)
	time.Sleep(100 * time.Millisecond)
	select {
	case <-sess.done:
		t.Fatal("closed mid-turn")
	default:
	}
	e.appendLog(t, id, answerLine(2))
	waitUntil(t, "session closed", func() bool {
		select {
		case <-sess.done:
			return true
		default:
			return false
		}
	})
	e.waitAudit(t, "prompt_reloaded", "session="+id, "from="+from, "to="+to, "policy=restart")
	if asks, _ := e.conv.state(); len(asks) != 0 {
		t.Errorf("asks = %q, want none", asks)
	}
	if got := instructions(t, ws); got != "wm1 "+ws {
		t.Errorf("instructions.md = %q: a restart leaves the file to the relaunch", got)
	}
}

// An adopted session cannot be closed from here, so restart falls back to
// next-launch.
func TestPromptReloadRestartAdoptedSkipped(t *testing.T) {
	e := newReloadEnv(t, map[string]string{
		"workingman.tmpl": "wm1 {{.Workspace}}",
		"prompts.yaml":    "reload:\n  workingman: restart\n",
	})
	const id = "workingman-agent"
	e.launch(t, workingmanSessionKey, id, agent.WorkingmanAgent, true)
	e.d.sessionsMu.Lock()
	ent := e.d.sessions[workingmanSessionKey]
	ent.sess = newReconciledSession(id, e.sessions, nil)
	e.d.sessions[workingmanSessionKey] = ent
	e.d.sessionsMu.Unlock()
	e.begin()

	e.edit(t, map[string]string{"workingman.tmpl": "wm2 changed {{.Workspace}}"})
	e.waitAudit(t, "prompt_reload_skipped", "session="+id, "policy=restart", "adopted session cannot be closed")
}

// An adopted daemon-supervised session gets its launch data rebuilt from its
// plan, as a relaunch would; a mismatched working dir does not.
func TestReconciledPromptData(t *testing.T) {
	base := t.TempDir()
	r := &runner.Runner{AcpLauncher: stubLauncher{}, SessionsRoot: filepath.Join(base, "sessions")}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(&safeBuf{}), WithRunner(r), WithWorkingmanAgent(WorkingmanAgentConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	dir := d.workingman.dir
	data := d.reconciledPromptData(session.Session{Workspaces: []string{dir}}, agent.WorkingmanAgent)
	if data == nil || data.Workspace != dir || data.SessionsRoot != filepath.Join(base, "sessions") {
		t.Fatalf("data = %+v", data)
	}
	if _, err := prompts.DefaultStore().Render(agent.WorkingmanAgent, *data); err != nil {
		t.Errorf("rebuilt data does not render: %v", err)
	}
	if d.reconciledPromptData(session.Session{Workspaces: []string{"/elsewhere"}}, agent.WorkingmanAgent) != nil {
		t.Error("rebuilt data for a session launched in another dir")
	}
	if d.reconciledPromptData(session.Session{}, agent.SleepyHeadAgent) != nil {
		t.Error("rebuilt sleepy-head data: it depends on the schedules behind at launch")
	}
	if d.reconciledPromptData(session.Session{}, agent.StepUpAgent) != nil {
		t.Error("rebuilt step-up data without a step-up agent")
	}
}
