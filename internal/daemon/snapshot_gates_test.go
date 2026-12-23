package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
)

// writeGatesRoot lays out one work stream, "gated", whose project declares two
// task gates (docs/proposals/agent-extensibility.md M.3):
//
//	cleared  success, both gates at pass: in the commit queue
//	held     success, security-review passed, test-coverage running: held
//	retried  ready again after test-coverage failed it, findings kept
//	plain    ready, no gates block
func writeGatesRoot(t *testing.T) (root, projectPath string) {
	t.Helper()
	root = t.TempDir()
	ws := filepath.Join(root, "gated")
	files := map[string]string{
		"project.yaml": `description: gated
branch: gated-branch
status: working
pipeline:
  task_gates: [security-review, test-coverage]
updated_by: agent
`,
		"tasks/cleared.yaml": `name: cleared
description: cleared
status: success
touches: ["a/**"]
succeeded_at: 2026-12-22T10:00:00Z
gates:
  - kind: security-review
    result: pass
    prompt: d4e5f6a1b2c3
    at: 2026-12-22T10:04:00Z
  - kind: test-coverage
    result: pass
    prompt: 0a1b2c3d4e5f
    at: 2026-12-22T10:06:00Z
`,
		"tasks/held.yaml": `name: held
description: held
status: success
touches: ["b/**"]
succeeded_at: 2026-12-22T09:00:00Z
gates:
  - kind: security-review
    result: pass
    prompt: d4e5f6a1b2c3
  - kind: test-coverage
    result: running
`,
		"tasks/retried.yaml": `name: retried
description: retried
status: ready
attempts: 1
touches: ["c/**"]
gates:
  - kind: security-review
    result: pass
    prompt: d4e5f6a1b2c3
  - kind: test-coverage
    result: fail
    prompt: 0a1b2c3d4e5f
    at: 2026-12-22T11:00:00Z
    summary: no tests for the new parser
    findings: |
      parse.go has no test
`,
		"tasks/plain.yaml": "name: plain\ndescription: plain\nstatus: ready\ntouches: []\n",
	}
	for name, body := range files {
		p := filepath.Join(ws, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, filepath.Join(ws, "project.yaml")
}

func snapshotTask(t *testing.T, pr ProjectSnapshot, name string) TaskSnapshot {
	t.Helper()
	for _, ts := range pr.Tasks {
		if ts.Name == name {
			return ts
		}
	}
	t.Fatalf("no task %q in %s", name, pr.WorkStream)
	return TaskSnapshot{}
}

// The snapshot carries the project's task gates and each task's gates: block,
// and a task held at a gate is not in the commit queue.
func TestSnapshotTaskGates(t *testing.T) {
	root, _ := writeGatesRoot(t)
	s := BuildOfflineSnapshot(OfflineOptions{Roots: []string{root}, SessionsRoot: t.TempDir()})
	pr := findProject(t, s, "gated")
	if strings.Join(pr.TaskGates, ",") != "security-review,test-coverage" {
		t.Errorf("task_gates = %v", pr.TaskGates)
	}
	if strings.Join(pr.CommitQueue, ",") != "cleared" {
		t.Errorf("commit_queue = %v, want only the gated-through task", pr.CommitQueue)
	}
	if held := snapshotTask(t, pr, "held"); held.QueuePosition != 0 || len(held.Gates) != 2 || held.Gates[1].Result != "running" || held.Gates[0].Prompt != "d4e5f6a1b2c3" {
		t.Errorf("held = %+v", held)
	}
	r := snapshotTask(t, pr, "retried")
	if len(r.Gates) != 2 {
		t.Fatalf("retried gates = %+v", r.Gates)
	}
	if g := r.Gates[1]; g.Kind != "test-coverage" || g.Result != "fail" || g.Summary != "no tests for the new parser" || g.At == nil || g.At.Hour() != 11 {
		t.Errorf("failed gate = %+v", g)
	}
	if p := snapshotTask(t, pr, "plain"); p.Gates != nil {
		t.Errorf("plain gates = %+v", p.Gates)
	}

	// Findings stay out of the snapshot; an ungated task has no gates key.
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	out := string(data)
	if strings.Contains(out, "parse.go has no test") || strings.Contains(out, `"findings"`) {
		t.Errorf("snapshot carries findings:\n%s", out)
	}
	if !strings.Contains(out, `"task_gates":["security-review","test-coverage"]`) {
		t.Errorf("snapshot JSON missing task_gates:\n%s", out)
	}

	// The clone the daemon publishes does not share the gates slices.
	c := cloneProjectSnapshot(pr)
	c.TaskGates[0] = "x"
	snapshotTask(t, c, "held").Gates[0].Kind = "x"
	if pr.TaskGates[0] != "security-review" || snapshotTask(t, pr, "held").Gates[0].Kind != "security-review" {
		t.Error("cloneProjectSnapshot aliased the gates")
	}
}

func TestSnapshotTextTaskGates(t *testing.T) {
	root, _ := writeGatesRoot(t)
	s := BuildOfflineSnapshot(OfflineOptions{Roots: []string{root}, SessionsRoot: t.TempDir()})
	var sb strings.Builder
	if err := s.WriteText(&sb); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	for _, want := range []string{
		"task gates: security-review, test-coverage\n",
		"queue: cleared\n",
		"gates=security-review:pass@d4e5f6a1b2c3,test-coverage:running",
		"gates=security-review:pass@d4e5f6a1b2c3,test-coverage:fail@0a1b2c3d4e5f(no tests for the new parser)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text output missing %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "- plain") && strings.Contains(line, "gates=") {
			t.Errorf("ungated task shows gates: %q", line)
		}
	}
}

// The API task view carries the gates: block with each failed gate's findings.
func TestAPITaskGates(t *testing.T) {
	f := newAPIFixture(t)
	writeProject(t, f.root, "gated", "description: d\nbranch: gated\nstatus: working\npipeline:\n  task_gates: [lint]\nupdated_by: agent\n")
	dir := filepath.Join(f.root, "gated", "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "name: fix\ndescription: d\nstatus: ready\nattempts: 1\ngates:\n  - kind: lint\n    result: fail\n    prompt: abc123\n    at: 2026-12-22T10:04:00Z\n    summary: unused import\n    findings: \"main.go:3 unused import\\n\"\n"
	if err := os.WriteFile(filepath.Join(dir, "fix.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("name: other\ndescription: d\nstatus: ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var l listOf[TaskResource]
	f.get(t, api.Prefix+"/projects/p_0.gated/tasks", &l)
	byName := map[string]TaskResource{}
	for _, r := range l.Items {
		byName[r.Name] = r
	}
	fix := byName["fix"]
	if len(fix.Gates) != 1 {
		t.Fatalf("fix gates = %+v (tasks %+v)", fix.Gates, l.Items)
	}
	if g := fix.Gates[0]; g.Kind != "lint" || g.Result != "fail" || g.Prompt != "abc123" || g.At == nil || g.Summary != "unused import" || g.Findings != "main.go:3 unused import\n" {
		t.Errorf("gate = %+v", g)
	}
	if other := byName["other"]; other.Gates == nil || len(other.Gates) != 0 {
		t.Errorf("an ungated task's gates = %#v, want []", other.Gates)
	}
}
