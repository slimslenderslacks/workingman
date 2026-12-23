package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

// The daemon's store, the one launches render from, records each new
// template_version under PromptsConfig.HistoryDir once, and audits it
// (docs/proposals/agent-extensibility.md X.4).
func TestPromptsHistoryRecordsLaunchVersions(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": "custom {{.TaskName}}\n"})
	history := filepath.Join(t.TempDir(), "prompt-history")
	r := &runner.Runner{}
	d, buf, _, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{dir}, HistoryDir: history}, r)
	if err != nil {
		t.Fatal(err)
	}
	var full string
	for range 3 {
		got, err := r.Prompts.Render(agent.TaskAgent, prompts.Data{TaskName: "x"})
		if err != nil {
			t.Fatal(err)
		}
		full = got.TemplateVersion
	}
	if _, err := d.PromptStore().Render(agent.CommitAgent, prompts.Data{TaskName: "x"}); err != nil {
		t.Fatal(err)
	}
	versions, err := prompts.ListHistory(history)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 {
		t.Fatalf("stored versions = %v, want the task's and the commit agent's", versions)
	}
	e, err := prompts.ReadHistory(history, prompts.ShortVersion(full))
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := e.Text("task.tmpl"); !ok || string(text) != "custom {{.TaskName}}\n" {
		t.Errorf("stored task.tmpl = %q", text)
	}
	if n := len(auditLines(buf, "prompt_history_stored")); n != 2 {
		t.Errorf("prompt_history_stored events = %d, want 2:\n%s", n, buf.String())
	}
}

// Without a HistoryDir the daemon records no history.
func TestPromptsNoHistoryDir(t *testing.T) {
	r := &runner.Runner{}
	_, buf, _, err := newPromptsDaemon(t, PromptsConfig{}, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Prompts.Render(agent.TaskAgent, prompts.Data{TaskName: "x"}); err != nil {
		t.Fatal(err)
	}
	if n := len(auditLines(buf, "prompt_history_stored")) + len(auditLines(buf, "prompt_history_error")); n != 0 {
		t.Errorf("history events without a HistoryDir: %d", n)
	}
}

// A history root that cannot be written is audited, and the render, so the
// launch, still succeeds.
func TestPromptsHistoryErrorDoesNotFailRender(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &runner.Runner{}
	_, buf, _, err := newPromptsDaemon(t, PromptsConfig{HistoryDir: filepath.Join(blocker, "history")}, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Prompts.Render(agent.TaskAgent, prompts.Data{TaskName: "x"}); err != nil {
		t.Fatalf("render failed on a history error: %v", err)
	}
	if n := len(auditLines(buf, "prompt_history_error")); n != 1 {
		t.Errorf("prompt_history_error events = %d, want 1:\n%s", n, buf.String())
	}
}
