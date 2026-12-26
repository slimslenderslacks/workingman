package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// TestDispatchRecordsPromptVersion: a task launch writes resolved_prompt with
// status: running, logs one prompt_rendered event, and the live session shows
// the version in ListSessions and the snapshot
// (docs/proposals/agent-extensibility.md X.4).
func TestDispatchRecordsPromptVersion(t *testing.T) {
	store := promptsStore(t, map[string]string{"task.tmpl": "custom task prompt for {{.TaskName}}\n"})
	full, err := store.Version(agent.TaskAgent)
	if err != nil {
		t.Fatal(err)
	}
	short := prompts.ShortVersion(full)

	d, buf, taskPath := runRunningDaemonPrompts(t, &agent.ProcessLauncher{}, "sleep 5", &task.Task{
		Name:        "work",
		Description: "do the work",
		Status:      task.StatusReady,
	}, store)
	expectKindSession(t, buf, "task", 1)

	got := mustLoadTask(t, taskPath)
	if got.Status != task.StatusRunning || got.ResolvedPrompt != short {
		t.Errorf("task after dispatch: status=%q resolved_prompt=%q, want running and %q", got.Status, got.ResolvedPrompt, short)
	}

	var rendered []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, " prompt_rendered ") {
			rendered = append(rendered, line)
		}
	}
	if len(rendered) != 1 {
		t.Fatalf("prompt_rendered events = %d, want 1:\n%s", len(rendered), buf.String())
	}
	for _, want := range []string{"kind=task", "task=work", "template_version=" + full, "rendered_sha=", "sources=task.tmpl:", "session=", "project="} {
		if !strings.Contains(rendered[0], want) {
			t.Errorf("prompt_rendered lacks %q: %s", want, rendered[0])
		}
	}

	var found bool
	for _, si := range d.ListSessions() {
		if si.AgentName == "task" {
			found = true
			if si.PromptVersion != short {
				t.Errorf("SessionInfo.PromptVersion = %q, want %q", si.PromptVersion, short)
			}
		}
	}
	if !found {
		t.Fatal("no task session tracked")
	}
	for _, s := range d.liveSessionSnapshots() {
		if s.Kind == "task" && s.PromptVersion != short {
			t.Errorf("snapshot PromptVersion = %q, want %q", s.PromptVersion, short)
		}
	}
}

// TestMarkTaskRunningKeepsResolvedPromptWhenEmpty: a push task, which runs no
// agent, passes no prompt and leaves resolved_prompt alone.
func TestMarkTaskRunningKeepsResolvedPromptWhenEmpty(t *testing.T) {
	root := t.TempDir()
	d, _, _ := newReviewDaemon(t, root)
	path := filepath.Join(root, "t.yaml")
	mustSaveTask(t, path, &task.Task{Name: "t", Status: task.StatusReady, ResolvedPrompt: "a1b2c3d4e5f6"})
	if !d.markTaskRunning(&task.Task{Name: "t", Path: path}, "") {
		t.Fatal("markTaskRunning did not mark a ready task")
	}
	if got := mustLoadTask(t, path); got.ResolvedPrompt != "a1b2c3d4e5f6" {
		t.Errorf("resolved_prompt = %q, want it kept", got.ResolvedPrompt)
	}
}

// TestDiskSessionShowsPromptVersion: a session read from session.json shows
// the prompt_version recorded there.
func TestDiskSessionShowsPromptVersion(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	if err := (session.Store{Root: root}).Write(session.Session{
		ID: "task-x", SandboxName: "p-x", Status: session.StatusRunning,
		CreatedAt: now, Kind: "task", PromptVersion: "a1b2c3d4e5f6",
	}); err != nil {
		t.Fatal(err)
	}
	got := diskSessions(root, nil, nil)
	if len(got) != 1 || got[0].PromptVersion != "a1b2c3d4e5f6" {
		t.Errorf("diskSessions = %+v, want one session at prompt a1b2c3d4e5f6", got)
	}
}
