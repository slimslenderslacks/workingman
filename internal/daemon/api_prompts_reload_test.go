package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

// launchOne is launch, without the second, promptless entry idleSession
// tracks under "key-<id>": a forced reload reports every tracked session.
func (e *reloadEnv) launchOne(t *testing.T, key, id string, kind agent.Kind, keepData bool) (*stubSession, string, string) {
	t.Helper()
	sess, ws, v := e.launch(t, key, id, kind, keepData)
	if key != "key-"+id {
		e.d.sessionsMu.Lock()
		delete(e.d.sessions, "key-"+id)
		e.d.sessionsMu.Unlock()
	}
	return sess, ws, v
}

func reloadRow(t *testing.T, res PromptReloadResult, id string) PromptReload {
	t.Helper()
	for _, r := range res.Sessions {
		if r.Session == id {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", id, res.Sessions)
	return PromptReload{}
}

// `orch prompts reload` applies notify at once, without the checker, and a
// second call finds the session up to date.
func TestReloadPromptsNotifyNow(t *testing.T) {
	e := newReloadEnv(t, map[string]string{"sleepy-head.tmpl": "v1 {{.Workspace}}"})
	const id = "sleepy-head"
	_, ws, from := e.launchOne(t, sleepyHeadSessionKey, id, agent.SleepyHeadAgent, true)
	e.start() // session prompt delivery, but no checker

	e.edit(t, map[string]string{"sleepy-head.tmpl": "version two {{.Workspace}}"})
	to := e.version(t, agent.SleepyHeadAgent)
	res, err := e.d.ReloadPrompts("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	row := reloadRow(t, res, id)
	want := PromptReload{Session: id, Kind: "sleepy-head", Policy: "notify", From: from, To: to, Outcome: reloadReloaded}
	if row != want {
		t.Errorf("row = %+v, want %+v", row, want)
	}
	if got := instructions(t, ws); got != "version two "+ws {
		t.Errorf("instructions.md = %q", got)
	}
	e.waitAudit(t, "prompt_reload_requested", "sessions=1")
	e.waitAudit(t, "prompt_reloaded", "session="+id, "from="+from, "to="+to, "policy=notify")
	waitUntil(t, "reload turn", func() bool { asks, _ := e.conv.state(); return len(asks) == 1 })

	res, err = e.d.ReloadPrompts("sleepy-head", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if row := reloadRow(t, res, id); row.Outcome != reloadUpToDate || row.From != to {
		t.Errorf("second call = %+v, want up_to_date at %s", row, to)
	}
}

// --policy restart restarts a session whose prompt has not changed, at its
// next idle point, once however often it is asked.
func TestReloadPromptsForcedRestart(t *testing.T) {
	e := newReloadEnv(t, map[string]string{"workingman.tmpl": "wm1 {{.Workspace}}"})
	const id = "workingman-agent"
	sess, _, v := e.launchOne(t, workingmanSessionKey, id, agent.WorkingmanAgent, true)
	e.appendLog(t, id, promptLine(2)) // mid-turn
	e.start()

	for i := 0; i < 2; i++ {
		res, err := e.d.ReloadPrompts("", id, prompts.ReloadRestart)
		if err != nil {
			t.Fatal(err)
		}
		row := reloadRow(t, res, id)
		if row.Outcome != reloadRestartQueued || row.Policy != "restart" || row.From != v || row.To != v {
			t.Errorf("call %d: row = %+v", i, row)
		}
	}
	time.Sleep(60 * time.Millisecond)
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
	e.waitAudit(t, "prompt_reloaded", "session="+id, "from="+v, "to="+v, "policy=restart")
	if n := strings.Count(e.buf.String(), "prompt_reloaded"); n != 1 {
		t.Errorf("prompt_reloaded logged %d times, want 1", n)
	}
}

// The wolf's pin is reported, and overridable for one call; an ephemeral
// session is never rewritten, whatever the override.
func TestReloadPromptsPinOverrideAndEphemeral(t *testing.T) {
	e := newReloadEnv(t, map[string]string{
		"wolf.tmpl": "wolf1 {{.Workspace}}",
		"task.tmpl": "task1 {{.Workspace}}",
	})
	_, wolfWS, wolfFrom := e.launchOne(t, "key-wolf", "wolf-main", agent.WolfAgent, true)
	_, taskWS, _ := e.launchOne(t, "key-task", "task-alpha", agent.TaskAgent, true)
	e.start()
	e.edit(t, map[string]string{"wolf.tmpl": "wolf2 changed {{.Workspace}}", "task.tmpl": "task2 changed {{.Workspace}}"})

	res, err := e.d.ReloadPrompts("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions = %+v, want the wolf alone (the task agent is ephemeral)", res.Sessions)
	}
	if row := reloadRow(t, res, "wolf-main"); row.Outcome != reloadSkipped || row.Policy != "pin" || !strings.Contains(row.Reason, "pinned") {
		t.Errorf("wolf row = %+v", row)
	}
	if got := instructions(t, wolfWS); got != "wolf1 "+wolfWS {
		t.Errorf("wolf instructions.md = %q, want it pinned", got)
	}

	res, err = e.d.ReloadPrompts("task", "", prompts.ReloadNotify)
	if err != nil {
		t.Fatal(err)
	}
	if row := reloadRow(t, res, "task-alpha"); row.Outcome != reloadSkipped || row.Policy != "next-launch" || !strings.Contains(row.Reason, "ephemeral") {
		t.Errorf("task row = %+v", row)
	}
	if got := instructions(t, taskWS); got != "task1 "+taskWS {
		t.Errorf("task instructions.md = %q, want it untouched", got)
	}

	res, err = e.d.ReloadPrompts("wolf", "", prompts.ReloadNotify)
	if err != nil {
		t.Fatal(err)
	}
	if row := reloadRow(t, res, "wolf-main"); row.Outcome != reloadReloaded || row.From != wolfFrom {
		t.Errorf("overridden wolf row = %+v", row)
	}
	if got := instructions(t, wolfWS); got != "wolf2 changed "+wolfWS {
		t.Errorf("wolf instructions.md = %q, want the override's notify", got)
	}
}

func TestReloadPromptsErrors(t *testing.T) {
	e := newReloadEnv(t, nil)
	if _, err := e.d.ReloadPrompts("no-such-kind", "", ""); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("unknown kind: err = %v, want ErrInvalid", err)
	}
	if _, err := e.d.ReloadPrompts("", "nobody", ""); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown session: err = %v, want ErrNotFound", err)
	}
	res, err := e.d.ReloadPrompts("concierge", "", "")
	if err != nil || len(res.Sessions) != 0 || res.Sessions == nil {
		t.Errorf("no concierge: %+v, %v; want an empty list", res, err)
	}
	// Through the API source: nothing reloaded is a 200 no-op.
	w, err := apiSource{d: e.d}.ReloadPrompts(context.Background(), api.WriteRequest{}, api.PromptReloadRequest{Kind: "concierge"})
	if err != nil || !w.Noop {
		t.Errorf("api ReloadPrompts = %+v, %v; want a no-op", w, err)
	}
}

// A prompt is custom when any of its templates is not embedded: from the
// sources of a render the daemon made, else from the prompt history.
func TestSessionPromptCustom(t *testing.T) {
	if promptSourcesCustom([]string{"task.tmpl:embedded@v1", "escalation.tmpl:embedded@v1"}) {
		t.Error("embedded-only sources read as custom")
	}
	if !promptSourcesCustom([]string{"task.tmpl:embedded@v1", "partials/x.tmpl:/p/partials/x.tmpl"}) {
		t.Error("an override source did not read as custom")
	}

	e := newReloadEnv(t, map[string]string{"workingman.tmpl": "wm {{.Workspace}}"})
	hist := t.TempDir()
	e.d.prompts.cfg = &PromptsConfig{HistoryDir: hist}
	h := prompts.NewHistory(hist)
	custom, err := e.store.Render(agent.WorkingmanAgent, prompts.Data{Kind: agent.WorkingmanAgent})
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := prompts.DefaultStore().Render(agent.CommitAgent, prompts.Fixtures(agent.CommitAgent)[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []prompts.Rendered{custom, embedded} {
		if _, err := h.Record(r); err != nil {
			t.Fatal(err)
		}
	}
	if !e.d.sessionPromptCustom(runner.NewSessionPrompt(custom)) {
		t.Error("a rendered override did not read as custom")
	}
	if e.d.sessionPromptCustom(runner.NewSessionPrompt(embedded)) {
		t.Error("a rendered default read as custom")
	}
	// An adopted session knows only its version.
	if !e.d.sessionPromptCustom(runner.SessionPrompt{Version: custom.ShortVersion()}) {
		t.Error("the history's override version did not read as custom")
	}
	if e.d.sessionPromptCustom(runner.SessionPrompt{Version: embedded.ShortVersion()}) {
		t.Error("the history's embedded version read as custom")
	}
	if e.d.sessionPromptCustom(runner.SessionPrompt{Version: "0123456789ab"}) {
		t.Error("a version the history lacks read as custom")
	}

	// The live snapshot and the API session view carry the mark.
	e.launchOne(t, workingmanSessionKey, "workingman-agent", agent.WorkingmanAgent, true)
	var found bool
	for _, s := range e.d.liveSessionSnapshots() {
		if s.ACP != nil && s.ACP.SessionID == "workingman-agent" || s.TabName == "workingman-agent" {
			found = true
			if !s.PromptCustom || s.PromptVersion != custom.ShortVersion() {
				t.Errorf("snapshot session = %+v, want custom at %s", s, custom.ShortVersion())
			}
		}
	}
	if !found {
		t.Error("the workingman session is not in the live snapshot")
	}
}
