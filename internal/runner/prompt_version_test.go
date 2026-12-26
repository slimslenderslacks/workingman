package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/setup"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// TestStartRendersFromRunnerPrompts: a launch renders through Runner.Prompts
// and records the render's version in .orch/context.yaml, session.json and
// the SessionConfig (docs/proposals/agent-extensibility.md X.3, X.4).
func TestStartRendersFromRunnerPrompts(t *testing.T) {
	store := promptsStore(t, map[string]string{"task.tmpl": "custom prompt for {{.TaskName}}\n"})
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  &fakeLauncher{},
		Kit:          "kit-ref",
		SessionsRoot: sessionsRoot,
		Prompts:      store,
	}
	_, cfg, err := r.StartConfigured(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
		TaskName:    "first",
	})
	if err != nil {
		t.Fatalf("StartConfigured: %v", err)
	}

	full, err := store.Version(agent.TaskAgent)
	if err != nil {
		t.Fatal(err)
	}
	short := prompts.ShortVersion(full)
	if got := r.PromptVersion(agent.TaskAgent); got != short {
		t.Errorf("PromptVersion = %q, want %q", got, short)
	}
	if cfg.Prompt.Version != short || cfg.Prompt.TemplateVersion != full || len(cfg.Prompt.RenderedSHA) != 64 {
		t.Errorf("cfg.Prompt = %+v, want version %s / %s and a sha256", cfg.Prompt, short, full)
	}
	if len(cfg.Prompt.Sources) != 1 || !strings.HasPrefix(cfg.Prompt.Sources[0], "task.tmpl:") || !strings.HasSuffix(cfg.Prompt.Sources[0], "task.tmpl") {
		t.Errorf("cfg.Prompt.Sources = %v, want the override's task.tmpl", cfg.Prompt.Sources)
	}

	dir := filepath.Join(wsRoot, "feat-x", ".orch")
	instr, err := os.ReadFile(filepath.Join(dir, "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(instr) != "custom prompt for first\n" {
		t.Errorf("instructions.md = %q, want the override's render", instr)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "context.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var ctxFile setup.Context
	if err := yaml.Unmarshal(raw, &ctxFile); err != nil {
		t.Fatal(err)
	}
	if ctxFile.Prompt == nil || ctxFile.Prompt.Version != short || len(ctxFile.Prompt.Sources) != 1 || ctxFile.Prompt.Sources[0].Template != "task.tmpl" {
		t.Errorf("context.yaml prompt block = %+v, want version %s and the task.tmpl source:\n%s", ctxFile.Prompt, short, raw)
	}

	rec, err := session.Store{Root: sessionsRoot}.Read("task-first")
	if err != nil {
		t.Fatal(err)
	}
	if rec.PromptVersion != short {
		t.Errorf("session.json prompt_version = %q, want %q", rec.PromptVersion, short)
	}
}

// TestStartDefaultsToPackagePrompts: with no Runner.Prompts a launch renders
// the embedded defaults, and a host session's config carries the version too.
func TestStartDefaultsToPackagePrompts(t *testing.T) {
	workingDir := t.TempDir()
	projectPath := filepath.Join(workingDir, "project.yaml")
	_ = os.WriteFile(projectPath, nil, 0o644)
	r := &Runner{
		Launcher: &fakeLauncher{},
		Command:  func(agent.Kind, string) []string { return []string{"true"} },
	}
	_, cfg, err := r.StartConfigured(context.Background(), Plan{
		Kind:        agent.ProjectAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
	})
	if err != nil {
		t.Fatalf("StartConfigured: %v", err)
	}
	full, err := prompts.DefaultStore().Version(agent.ProjectAgent)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prompt.Version != prompts.ShortVersion(full) {
		t.Errorf("cfg.Prompt.Version = %q, want the embedded %q", cfg.Prompt.Version, prompts.ShortVersion(full))
	}
	for _, src := range cfg.Prompt.Sources {
		if !strings.Contains(src, ":embedded@") {
			t.Errorf("source %q is not embedded", src)
		}
	}
	want, err := prompts.Render(agent.ProjectAgent, prompts.Data{
		Workspace:   workingDir,
		ProjectPath: projectPath,
		ProjectName: filepath.Base(filepath.Dir(projectPath)),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(workingDir, ".orch", "instructions.md"))
	if string(got) != want {
		t.Errorf("instructions.md differs from prompts.Render")
	}
}
