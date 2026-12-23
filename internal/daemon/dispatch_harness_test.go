package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// The harnesses file of these tests: two tool chain images beside the
// built-ins (claude-acp on base:1, codex-acp on its default).
const testHarnesses = `harnesses:
  - name: claude-acp-java
    agent: claude
    image: acme/java:1
  - name: claude-acp-node
    agent: claude
    image: acme/node:1
`

// harnessTestDaemon is a daemon whose runner launches every kind under ACP,
// with testHarnesses registered, recording each launch.
func harnessTestDaemon(t *testing.T) (*Daemon, *recordingLauncher, *safeBuf) {
	t.Helper()
	hfPath := filepath.Join(t.TempDir(), "harnesses.yaml")
	if err := os.WriteFile(hfPath, []byte(testHarnesses), 0o644); err != nil {
		t.Fatal(err)
	}
	buf := &safeBuf{}
	a := audit.New(buf)
	lch, acp := &recordingLauncher{}, &recordingLauncher{}
	d, err := newDaemon(t, []string{t.TempDir()}, a, WithRunner(&runner.Runner{
		Workspaces:   workspace.NewStub(t.TempDir()),
		Launcher:     lch,
		AcpLauncher:  acp,
		Audit:        a,
		Image:        "base:1",
		HarnessFile:  runner.NewHarnessFile(hfPath, nil),
		SessionsRoot: t.TempDir(),
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() { cancel(); acp.closeAll(); lch.closeAll(); _ = d.watcher.Close() })
	return d, acp, buf
}

// harnessTestProject writes project p (with its tasks) under a fresh control
// dir and returns its path.
func harnessTestProject(t *testing.T, p *project.Project, tasks ...*task.Task) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "widget")
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tk := range tasks {
		tk.Path = filepath.Join(dir, "tasks", tk.Name+".yaml")
		if tk.Model == "" {
			tk.Model = task.ModelDefault
		}
		if err := task.Save(tk.Path, tk); err != nil {
			t.Fatal(err)
		}
	}
	if p.Branch == "" {
		p.Branch = "feat/widget"
	}
	if p.Description == "" {
		p.Description = "ship the widget"
	}
	path := filepath.Join(dir, "project.yaml")
	if err := project.SaveAs(path, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	return path
}

// templateOf is the --template argument of the last launch of kind k: the
// image its sandbox is created from.
func templateOf(t *testing.T, acp *recordingLauncher, k agent.Kind) string {
	t.Helper()
	specs := acp.launched()
	for i := len(specs) - 1; i >= 0; i-- {
		if specs[i].Kind != k {
			continue
		}
		cmd := specs[i].Command
		if j := slices.Index(cmd, "--template"); j >= 0 && j+1 < len(cmd) {
			return cmd[j+1]
		}
		return ""
	}
	t.Fatalf("no %s launch; launches = %d", k, len(specs))
	return ""
}

// The precedence of agent-extensibility.md I.2: the task's harness, then the
// project's, then the daemon default; planning ignores task harnesses.
func TestHarnessPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name             string
		taskH, projectH  string
		wantTask, wantPl string
	}{
		{"neither", "", "", "", ""},
		{"project only", "", "claude-acp-java", "claude-acp-java", "claude-acp-java"},
		{"task only", "codex-acp", "", "codex-acp", ""},
		{"task wins", "claude-acp-node", "claude-acp-java", "claude-acp-node", "claude-acp-java"},
		{"blank task", "  ", "claude-acp-java", "claude-acp-java", "claude-acp-java"},
	} {
		p := &project.Project{Harness: tc.projectH}
		tk := &task.Task{Harness: tc.taskH}
		if got := taskHarness(p, tk); got != tc.wantTask {
			t.Errorf("%s: taskHarness = %q, want %q", tc.name, got, tc.wantTask)
		}
		if got := planningHarness(p); got != tc.wantPl {
			t.Errorf("%s: planningHarness = %q, want %q", tc.name, got, tc.wantPl)
		}
	}
}

func TestKnownHarness(t *testing.T) {
	d, _, _ := harnessTestDaemon(t)
	for _, name := range []string{"", "claude-acp", "codex-acp", "claude-acp-java"} {
		if err := d.knownHarness(name); err != nil {
			t.Errorf("knownHarness(%q) = %v", name, err)
		}
	}
	err := d.knownHarness("claude-acp-rust")
	if err == nil || !strings.Contains(err.Error(), `unknown harness "claude-acp-rust"`) || !strings.Contains(err.Error(), "claude-acp-java") {
		t.Errorf("knownHarness(unknown) = %v, want unknown with the available list", err)
	}
	// Without a runner there is no registry to check against.
	if err := (&Daemon{}).knownHarness("anything"); err != nil {
		t.Errorf("no runner: %v", err)
	}
}

// The task agent runs under the task's harness, else the project's.
func TestLaunchTaskAgentHarness(t *testing.T) {
	for _, tc := range []struct{ name, taskH, projectH, want string }{
		{"default", "", "", "base:1"},
		{"project", "", "claude-acp-java", "acme/java:1"},
		{"task over project", "claude-acp-node", "claude-acp-java", "acme/node:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, acp, buf := harnessTestDaemon(t)
			tk := &task.Task{Name: "build", Description: "build it", Status: task.StatusRunning, Harness: tc.taskH}
			p := &project.Project{Status: project.StatusWorking, Harness: tc.projectH}
			pp := harnessTestProject(t, p, tk)
			d.launchTaskAgent(pp, p, tk)
			if got := templateOf(t, acp, agent.TaskAgent); got != tc.want {
				t.Errorf("task template = %q, want %q\naudit:\n%s", got, tc.want, buf.String())
			}
		})
	}
}

// The commit agent inherits the task's effective harness.
func TestStartCommitAgentHarness(t *testing.T) {
	for _, tc := range []struct{ name, taskH, projectH, want string }{
		{"default", "", "", "base:1"},
		{"project", "", "claude-acp-java", "acme/java:1"},
		{"task over project", "claude-acp-node", "claude-acp-java", "acme/node:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, acp, buf := harnessTestDaemon(t)
			tk := &task.Task{Name: "build", Description: "build it", Status: task.StatusSuccess, Harness: tc.taskH}
			p := &project.Project{Status: project.StatusWorking, Harness: tc.projectH}
			pp := harnessTestProject(t, p, tk)
			d.beginCommit(pp, tk.Name)
			d.startCommitAgent(pp, p, tk)
			if got := templateOf(t, acp, agent.CommitAgent); got != tc.want {
				t.Errorf("commit template = %q, want %q\naudit:\n%s", got, tc.want, buf.String())
			}
		})
	}
}

// Planning follows the project's harness, and an unknown one blocks the
// project at planning with the reason, launching nothing.
func TestLaunchPlanningAgentProjectHarness(t *testing.T) {
	d, acp, _ := harnessTestDaemon(t)
	p := &project.Project{Status: project.StatusReady, Harness: "claude-acp-java"}
	pp := harnessTestProject(t, p)
	d.launchPlanningAgent(pp, p)
	if got := templateOf(t, acp, agent.PlanningAgent); got != "acme/java:1" {
		t.Errorf("planning template = %q, want acme/java:1", got)
	}

	d, acp, buf := harnessTestDaemon(t)
	p = &project.Project{Status: project.StatusReady, Harness: "claude-acp-rust"}
	pp = harnessTestProject(t, p)
	d.launchPlanningAgent(pp, p)
	if n := acp.countKind(agent.PlanningAgent); n != 0 {
		t.Errorf("planning launched %d times under an unknown project harness", n)
	}
	got, err := project.Load(pp)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != project.StatusBlocked || !strings.Contains(got.BlockedReason, `project harness: unknown harness "claude-acp-rust"`) {
		t.Errorf("project = %s %q, want blocked on the unknown project harness", got.Status, got.BlockedReason)
	}
	if !strings.Contains(buf.String(), "planning_harness_error") {
		t.Errorf("no planning_harness_error in audit:\n%s", buf.String())
	}
	// The wolf summoned for it starts, on the default harness, so it can
	// fix the name.
	if got := templateOf(t, acp, agent.WolfAgent); got != "base:1" {
		t.Errorf("wolf template = %q, want the default base:1", got)
	}
}

// The ACP wolf follows the project harness; the host-path wolf has no image.
func TestLaunchWolfAgentProjectHarness(t *testing.T) {
	d, acp, _ := harnessTestDaemon(t)
	p := &project.Project{Status: project.StatusBlocked, Harness: "claude-acp-java"}
	pp := harnessTestProject(t, p)
	d.launchWolfAgent(pp, p, "task failed")
	if got := templateOf(t, acp, agent.WolfAgent); got != "acme/java:1" {
		t.Errorf("wolf template = %q, want acme/java:1", got)
	}

	d, _, buf := harnessTestDaemon(t)
	if h := d.wolfHarness(pp, &project.Project{Harness: "claude-acp-rust"}); h != "" {
		t.Errorf("wolfHarness(unknown) = %q, want the default", h)
	}
	if !strings.Contains(buf.String(), "wolf_harness_default") {
		t.Errorf("no wolf_harness_default in audit:\n%s", buf.String())
	}
	d.runner.WolfOnHost = true
	if h := d.wolfHarness(pp, p); h != "" {
		t.Errorf("host wolf harness = %q, want none", h)
	}
}

// Review and archive keep the daemon default whatever the project names.
func TestReviewAndArchiveKeepDefaultHarness(t *testing.T) {
	d, acp, buf := harnessTestDaemon(t)
	stubArchivePublish(t, nil)
	p := cleanupTestProject()
	p.Harness = "claude-acp-java"
	pp := seedCleanupProject(t, t.TempDir(), p)
	d.dispatchProject(pp, p)
	if got := templateOf(t, acp, agent.ArchiveAgent); got != "base:1" {
		t.Errorf("archive template = %q, want base:1\naudit:\n%s", got, buf.String())
	}
	if plan := d.reviewAgentPlan(pp, p); plan.Harness != "" {
		t.Errorf("review plan harness = %q, want the default", plan.Harness)
	}
}

// loadTaskGraph blocks the project, before any worktree is cut, when a task
// that can still launch names an unknown harness or inherits an unknown
// project harness.
func TestLoadTaskGraphHarnessValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		projectH string
		tasks    []*task.Task
		want     string // blocked_reason substring; "" loads
	}{
		{"known", "claude-acp-java", []*task.Task{{Name: "a", Status: task.StatusReady, Harness: "claude-acp-node"}, {Name: "b", Status: task.StatusReady}}, ""},
		{"unknown task harness", "", []*task.Task{{Name: "a", Status: task.StatusReady, Harness: "nope"}}, `task "a": unknown harness "nope"`},
		{"committed task is not relaunched", "", []*task.Task{{Name: "a", Status: task.StatusCommitted, Harness: "nope"}, {Name: "b", Status: task.StatusReady}}, ""},
		{"unknown project harness, inherited", "nope", []*task.Task{{Name: "a", Status: task.StatusReady}}, `project harness: unknown harness "nope"`},
		{"unknown project harness, overridden", "nope", []*task.Task{{Name: "a", Status: task.StatusReady, Harness: "codex-acp"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, buf := harnessTestDaemon(t)
			p := &project.Project{Status: project.StatusWorking, Harness: tc.projectH}
			pp := harnessTestProject(t, p, tc.tasks...)
			g, ok := d.loadTaskGraph(pp, p)
			got, err := project.Load(pp)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if !ok || g == nil || got.Status != project.StatusWorking {
					t.Errorf("loadTaskGraph = %v, project %s %q; want it to load\naudit:\n%s", ok, got.Status, got.BlockedReason, buf.String())
				}
				return
			}
			if ok || got.Status != project.StatusBlocked || !strings.Contains(got.BlockedReason, tc.want) {
				t.Errorf("loadTaskGraph = %v, project %s %q; want blocked containing %q", ok, got.Status, got.BlockedReason, tc.want)
			}
			if !strings.Contains(buf.String(), "taskgraph_harness_error") {
				t.Errorf("no taskgraph_harness_error in audit:\n%s", buf.String())
			}
		})
	}
}

// The snapshot's acp_image lists the registry entries with images.
func TestSnapshotHarnessImages(t *testing.T) {
	d, _, _ := harnessTestDaemon(t)
	got := d.harnessImages()
	names := make([]string, len(got))
	for i, e := range got {
		names[i] = e.Name
	}
	if strings.Join(names, ",") != "claude-acp,codex-acp,claude-acp-java,claude-acp-node" {
		t.Fatalf("acp_image names = %v", names)
	}
	if got.Image("claude-acp") != "base:1" || got.Image("claude-acp-java") != "acme/java:1" || got.Image("codex-acp") != runner.DefaultCodexImage {
		t.Errorf("acp_image = %+v", got)
	}
	if s := d.daemonInfo(); s.AcpImage.Image("claude-acp-node") != "acme/node:1" {
		t.Errorf("daemonInfo.AcpImage = %+v", s.AcpImage)
	}
}

// acp_image reads as a list, and a legacy snapshot's single image string as
// the claude-acp entry, so orch harness keeps working against an older daemon.
func TestHarnessImagesUnmarshal(t *testing.T) {
	var info DaemonInfo
	if err := json.Unmarshal([]byte(`{"acp_image":"base:0"}`), &info); err != nil {
		t.Fatal(err)
	}
	if info.AcpImage.Image(task.HarnessDefault) != "base:0" || len(info.AcpImage) != 1 {
		t.Errorf("legacy acp_image = %+v", info.AcpImage)
	}
	in := DaemonInfo{AcpImage: HarnessImages{{Name: "claude-acp", Agent: "claude", Image: "base:1"}, {Name: "claude-acp-java", Agent: "claude", Image: "acme/java:1"}}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var back DaemonInfo
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(back.AcpImage, in.AcpImage) {
		t.Errorf("round trip = %+v, want %+v", back.AcpImage, in.AcpImage)
	}
	if s := in.AcpImage.String(); s != "claude-acp=base:1 claude-acp-java=acme/java:1" {
		t.Errorf("String = %q", s)
	}
}
