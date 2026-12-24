package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/prompts"
)

// GET /prompts (api.Prompts) reports the daemon's own store: its layers, and
// the layer each template resolves to.
func TestPromptResolutionServesDaemonStore(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": "mine {{.TaskPath}} {{.TaskBranch}} {{.Workspace}}\n"})
	d, _, _, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{dir}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var src api.Source = apiSource{d}
	p, ok := src.(api.Prompts)
	if !ok {
		t.Fatal("the daemon's API source does not serve /prompts")
	}
	v, err := p.PromptResolution(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r, ok := v.(prompts.Resolution)
	if !ok {
		t.Fatalf("PromptResolution = %T", v)
	}
	if len(r.Layers) != 2 || r.Layers[0] != dir {
		t.Errorf("Layers = %q", r.Layers)
	}
	for _, tr := range r.Templates {
		want := "embedded"
		if tr.Template == "task.tmpl" {
			want = dir
		}
		if tr.Layer != want {
			t.Errorf("%s resolves to %s, want %s", tr.Template, tr.Layer, want)
		}
	}
}

// TaskLaunchData builds a task's launch data as dispatch would: the project
// beside tasks/, the worktree dispatch would cut, the attempt and the gates
// sent back; and the commit agent's verify check.
func TestTaskLaunchData(t *testing.T) {
	root := t.TempDir()
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "proj", "project.yaml"), "description: d\nbranch: feat\nstatus: working\nverify: make check\nrepos:\n  - org: o\n    name: r\n")
	taskPath := filepath.Join(root, "proj", "tasks", "build.yaml")
	write(taskPath, "name: build\ndescription: b\nstatus: ready\nattempts: 2\ngates:\n  - kind: security-review\n    result: fail\n    summary: leaks\n")

	data, err := TaskLaunchData(agent.TaskAgent, taskPath, "/ws/feat")
	if err != nil {
		t.Fatal(err)
	}
	if data.TaskName != "build" || data.TaskPath != taskPath || data.ProjectPath != filepath.Join(root, "proj", "project.yaml") || data.Branch != "feat" {
		t.Errorf("data = %+v", data)
	}
	if data.Workspace != "/ws/feat/.worktrees/build" || data.TaskWorktree != data.Workspace || data.TaskBranch != "wm/feat/build" {
		t.Errorf("worktree: workspace=%q worktree=%q branch=%q", data.Workspace, data.TaskWorktree, data.TaskBranch)
	}
	if data.Attempt != 2 || data.Resumed || len(data.GateFindings) != 1 || data.GateFindings[0].Kind != "security-review" {
		t.Errorf("attempt=%d resumed=%v gates=%+v", data.Attempt, data.Resumed, data.GateFindings)
	}
	if len(data.Repos) != 1 || data.Repos[0].DirName != "r" {
		t.Errorf("repos = %+v", data.Repos)
	}
	if _, err := prompts.DefaultStore().Render(agent.TaskAgent, data); err != nil {
		t.Errorf("render: %v", err)
	}

	commit, err := TaskLaunchData(agent.CommitAgent, taskPath, "/ws/feat")
	if err != nil {
		t.Fatal(err)
	}
	if commit.Workspace != "/ws/feat" || commit.Verify != "make check" {
		t.Errorf("commit: workspace=%q verify=%q", commit.Workspace, commit.Verify)
	}

	if _, err := TaskLaunchData(agent.PlanningAgent, taskPath, ""); err == nil || !strings.Contains(err.Error(), "only task and commit") {
		t.Errorf("planning: err = %v", err)
	}
}
