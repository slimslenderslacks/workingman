package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

// badTaskTemplate fails validation: the field does not exist.
const badTaskTemplate = "{{.NoSuchField}}\n"

// newPromptsDaemon is a daemon over a fresh root with WithPrompts(cfg), a
// runner and a recording problem sink.
func newPromptsDaemon(t *testing.T, cfg PromptsConfig, r *runner.Runner) (*Daemon, *safeBuf, *recordingSink, error) {
	t.Helper()
	buf := &safeBuf{}
	sink := &recordingSink{}
	if r == nil {
		r = &runner.Runner{}
	}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), WithRunner(r), WithPrompts(cfg), WithProblemSink(sink))
	if d != nil {
		t.Cleanup(func() { _ = d.watcher.Close() })
	}
	return d, buf, sink, err
}

func auditLines(buf *safeBuf, event string) []string {
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, " "+event+" ") || strings.HasSuffix(line, " "+event) {
			out = append(out, line)
		}
	}
	return out
}

// The daemon builds its own store over the prompt dirs, hands it and the dirs
// to the runner, and logs the active layers and the templates they override.
func TestPromptsStoreHandedToRunner(t *testing.T) {
	high, low := t.TempDir(), t.TempDir()
	prompts.WriteTestFiles(t, high, map[string]string{"task.tmpl": "high {{.TaskName}}\n"})
	prompts.WriteTestFiles(t, low, map[string]string{
		"task.tmpl":                 "low {{.TaskName}}\n",
		"commit.tmpl":               "low commit {{.TaskName}} {{.TaskBranch}} {{.TaskPath}}\n",
		"partials/house-style.tmpl": `{{define "house"}}style{{end}}`,
	})
	r := &runner.Runner{}
	d, buf, _, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{high, low}}, r)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if r.Prompts == nil || r.Prompts != d.PromptStore() {
		t.Fatal("runner.Prompts is not the daemon's store")
	}
	if len(r.PromptDirs) != 2 || r.PromptDirs[0] != high || r.PromptDirs[1] != low {
		t.Errorf("runner.PromptDirs = %v, want [%s %s]", r.PromptDirs, high, low)
	}
	got, err := r.Prompts.Render(agent.TaskAgent, prompts.Data{TaskName: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "high x\n" {
		t.Errorf("task render = %q, want the first dir's template", got.Text)
	}
	cfgs := auditLines(buf, "prompts_config")
	if len(cfgs) != 1 {
		t.Fatalf("prompts_config events = %d:\n%s", len(cfgs), buf.String())
	}
	for _, want := range []string{"layers=" + high + "," + low + ",embedded@", "overridden=commit.tmpl,task.tmpl", "partials=partials/house-style.tmpl", "strict=false"} {
		if !strings.Contains(cfgs[0], want) {
			t.Errorf("prompts_config lacks %q: %s", want, cfgs[0])
		}
	}
	if n := len(auditLines(buf, "prompts_layer")); n != 2 {
		t.Errorf("prompts_layer events = %d, want 2", n)
	}
}

// Without WithPrompts the runner keeps the package default store.
func TestNoPromptsConfigKeepsDefaults(t *testing.T) {
	r := &runner.Runner{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(&safeBuf{}), WithRunner(r))
	if err != nil {
		t.Fatal(err)
	}
	defer d.watcher.Close()
	if r.Prompts != nil || r.PromptDirs != nil || d.PromptStore() != prompts.DefaultStore() {
		t.Error("runner prompts changed without WithPrompts")
	}
}

// With --prompts-strict a bad override layer fails New, so the launch fails.
func TestPromptsStrictBadLayerFailsStartup(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": badTaskTemplate})
	_, buf, _, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{dir}, Strict: true}, nil)
	if err == nil {
		t.Fatal("New with a bad strict layer succeeded")
	}
	if n := len(auditLines(buf, "prompt_set_invalid")); n != 1 {
		t.Errorf("prompt_set_invalid events = %d, want 1:\n%s", n, buf.String())
	}
}

// A prompt dir may not overlap a watched root: control dirs are mounted into
// sandboxes.
func TestPromptsDirInsideRootRefused(t *testing.T) {
	root := t.TempDir()
	d, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), WithPrompts(PromptsConfig{Dirs: []string{filepath.Join(root, "prompts")}}))
	if err == nil {
		d.watcher.Close()
		t.Fatal("New accepted a prompt dir inside a root")
	}
	if !strings.Contains(err.Error(), "overlaps watched root") {
		t.Errorf("err = %v", err)
	}
}

// Leniently, a bad layer at startup is audited at once and notified once Run
// starts, then never again for the same fingerprint; a new bad edit is
// notified once more.
func TestPromptSetInvalidNotifiedOncePerFingerprint(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": badTaskTemplate})
	d, buf, sink, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{dir}}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if n := len(auditLines(buf, "prompt_set_invalid")); n != 1 {
		t.Fatalf("prompt_set_invalid events = %d, want 1:\n%s", n, buf.String())
	}
	if line := auditLines(buf, "prompt_set_invalid")[0]; !strings.Contains(line, "startup=true") || !strings.Contains(line, "task.tmpl") {
		t.Errorf("prompt_set_invalid = %s", line)
	}
	if n := len(sink.all()); n != 0 {
		t.Fatalf("notified before Run: %d", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.beginPrompts(ctx)
	if got := sink.all(); len(got) != 1 || !strings.Contains(got[0].Subject, "task.tmpl") || !strings.Contains(got[0].Body, "embedded defaults") {
		t.Fatalf("notifications after Run = %+v, want one naming task.tmpl", got)
	}

	// Renders keep using the embedded defaults and report nothing new.
	for i := 0; i < 3; i++ {
		if _, err := d.PromptStore().Render(agent.TaskAgent, prompts.Data{TaskName: "x"}); err != nil {
			t.Fatalf("lenient render: %v", err)
		}
	}
	// A report for a fingerprint already notified is not sent twice.
	ev := prompts.InvalidSet{Fingerprint: "f1", File: "x.tmpl", Err: os.ErrInvalid}
	d.promptSetInvalid(ev)
	d.promptSetInvalid(ev)
	if n := len(sink.all()); n != 2 {
		t.Fatalf("notifications = %d after a repeated report, want 2", n)
	}

	// A different bad edit is a new fingerprint: one more notification.
	writeLater(t, filepath.Join(dir, "task.tmpl"), "{{.AlsoMissing}}\n")
	d.PromptStore().Config()
	d.PromptStore().Config()
	if n := len(sink.all()); n != 3 {
		t.Fatalf("notifications = %d after a second bad edit, want 3", n)
	}
}

// The prompt-dir watch rebuilds early: a bad edit is audited and notified
// when the file is saved, with no launch.
func TestPromptsWatchReportsBadEditOnSave(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": "good {{.TaskName}}\n"})
	d, buf, sink, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{dir}}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.beginPrompts(ctx)
	writeLater(t, filepath.Join(dir, "task.tmpl"), badTaskTemplate)
	deadline := time.Now().Add(5 * time.Second)
	for len(sink.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(sink.all()); n != 1 {
		t.Fatalf("notifications = %d after a bad save, want 1:\n%s", n, buf.String())
	}
	if n := len(auditLines(buf, "prompt_set_invalid")); n != 1 {
		t.Errorf("prompt_set_invalid events = %d, want 1", n)
	}
}

// writeLater rewrites path with an mtime after its current one, so the
// store's stat pass sees the change even on a coarse-mtime filesystem.
func writeLater(t *testing.T, path, content string) {
	t.Helper()
	var mtime time.Time
	if fi, err := os.Stat(path); err == nil {
		mtime = fi.ModTime()
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err == nil && !fi.ModTime().After(mtime) {
		later := mtime.Add(time.Second)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
	}
}

// Prompt dirs are never mounted into a sandbox: a launch whose mounts would
// hold one is refused before anything is launched, while a launch elsewhere
// goes ahead without one (docs/proposals/agent-extensibility.md X.8).
func TestPromptDirsNeverMountedIntoSandbox(t *testing.T) {
	orchDir := filepath.Join(t.TempDir(), "alpha")
	promptDir := filepath.Join(orchDir, "prompts")
	if err := os.MkdirAll(promptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(orchDir, "project.yaml")
	acp := &sessionLauncher{}
	r := &runner.Runner{AcpLauncher: acp, Kit: "kit-ref", Image: "img:2", SessionsRoot: t.TempDir()}
	d, _, _, err := newPromptsDaemon(t, PromptsConfig{Dirs: []string{promptDir}}, r)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.ctx = context.Background()

	plans := map[string]runner.Plan{
		"working dir holds it": {Kind: agent.ProjectAgent, WorkingDir: orchDir, ProjectPath: projectPath},
		"writable mount":       {Kind: agent.WorkingmanAgent, WorkingDir: t.TempDir(), ProjectPath: projectPath, WritableMounts: []string{orchDir}},
		"read-only mount":      {Kind: agent.WorkingmanAgent, WorkingDir: t.TempDir(), ProjectPath: projectPath, ReadOnlyMounts: []string{promptDir}},
	}
	for name, p := range plans {
		err := d.startSession(projectPath+"#"+name, p, nil)
		if err == nil || !strings.Contains(err.Error(), "prompt dir") {
			t.Errorf("%s: startSession err = %v, want a prompt dir refusal", name, err)
		}
	}
	if acp.last != nil {
		t.Fatal("a sandbox mounting a prompt dir was launched")
	}

	other := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.startSession(filepath.Join(other, "project.yaml"), runner.Plan{Kind: agent.ProjectAgent, WorkingDir: other, ProjectPath: filepath.Join(other, "project.yaml")}, nil); err != nil {
		t.Fatalf("startSession elsewhere: %v", err)
	}
	defer acp.last.Close()
	for _, s := range d.ListSessions() {
		for _, m := range s.Mounts {
			m = strings.TrimSuffix(m, runner.ReadOnlySuffix)
			if within(m, promptDir) || within(promptDir, m) {
				t.Errorf("session %s mounts %s, overlapping prompt dir %s", s.AgentName, m, promptDir)
			}
		}
	}
}
