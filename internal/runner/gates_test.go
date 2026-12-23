package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// A task gate's results reach the prompts they are for
// (docs/proposals/agent-extensibility.md M.3): a retry's findings the task
// prompt, the configured gates the planning prompt, gated tasks the wolf's.
func TestGatesReachPrompts(t *testing.T) {
	orch := t.TempDir()
	projectPath := filepath.Join(orch, "project.yaml")
	_ = os.WriteFile(projectPath, nil, 0o644)
	stubRoot := t.TempDir()
	wt := filepath.Join(stubRoot, "feat/x", ".worktrees", "api")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Workspaces: workspace.NewStub(stubRoot),
		Launcher:   &fakeLauncher{},
		Command:    func(agent.Kind, string) []string { return []string{"true"} },
	}
	repos := []workspace.Repo{{Identity: "github.com/docker/gateway"}}
	read := func(dir string) string {
		b, err := os.ReadFile(filepath.Join(dir, ".orch", "instructions.md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind: agent.TaskAgent, Branch: "feat/x", Repos: repos, ProjectPath: projectPath,
		TaskPath: filepath.Join(orch, "tasks", "api.yaml"), TaskName: "api",
		TaskWorktree: wt, TaskBranch: "wm/feat/x/api", Attempt: 1,
		GateFindings: []task.Gate{{Kind: "security-review", Result: task.GateFail, Summary: "logs the token", Findings: "handler.go:42"}},
	}); err != nil {
		t.Fatalf("Start task: %v", err)
	}
	if got := read(wt); !strings.Contains(got, "gate `security-review` failed your last attempt") ||
		!strings.Contains(got, "Gate `security-review`: logs the token") || !strings.Contains(got, "handler.go:42") {
		t.Errorf("task instructions missing the gate findings:\n%s", got)
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind: agent.PlanningAgent, WorkingDir: orch, Branch: "feat/x", Repos: repos,
		ProjectPath: projectPath, TasksDir: filepath.Join(orch, "tasks"),
		TaskGates: []string{"security-review", "test-coverage"},
	}); err != nil {
		t.Fatalf("Start planning: %v", err)
	}
	if got := read(orch); !strings.Contains(got, "`security-review`, `test-coverage`.") {
		t.Errorf("planning instructions missing the task gates:\n%s", got)
	}

	wolfDir := t.TempDir()
	if _, err := r.Start(context.Background(), Plan{
		Kind: agent.WolfAgent, WorkingDir: wolfDir, ProjectPath: projectPath,
		GatedTasks: []prompts.GatedTask{{Name: "ui", Path: "/orch/tasks/ui.yaml", Status: "success",
			Gates: PromptGates([]task.Gate{{Kind: "security-review", Result: task.GateBlock, Summary: "CSP"}})}},
	}); err != nil {
		t.Fatalf("Start wolf: %v", err)
	}
	if got := read(wolfDir); !strings.Contains(got, "  - ui (success, /orch/tasks/ui.yaml): `security-review` block\n") {
		t.Errorf("wolf instructions missing the gated task:\n%s", got)
	}
}
