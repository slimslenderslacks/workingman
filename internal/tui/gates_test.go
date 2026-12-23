package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/task"
)

var gateAt = time.Date(2026, 12, 22, 10, 4, 0, 0, time.UTC)

// writeGatedTasks saves a project's tasks at each point of the task gates
// (docs/proposals/agent-extensibility.md M.3) and returns the tasks dir:
// "cleared" passed both gates, "held" waits on its second, "retried" is
// re-running after a gate failed it and "plain" has no gates block.
func writeGatedTasks(t *testing.T) string {
	t.Helper()
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	early, late := gateAt.Add(-time.Hour), gateAt
	for _, tk := range []*task.Task{
		{Name: "cleared", Status: task.StatusSuccess, SucceededAt: &late, Areas: []string{"a"}, Gates: []task.Gate{
			{Kind: "security-review", Result: task.GatePass, Prompt: "d4e5f6a1b2c3", At: &gateAt},
			{Kind: "test-coverage", Result: task.GatePass, Prompt: "0a1b2c3d4e5f", At: &gateAt},
		}},
		{Name: "held", Status: task.StatusSuccess, SucceededAt: &early, Areas: []string{"b"}, Gates: []task.Gate{
			{Kind: "security-review", Result: task.GatePass, Prompt: "d4e5f6a1b2c3"},
			{Kind: "test-coverage", Result: task.GateRunning},
		}},
		{Name: "retried", Status: task.StatusReady, Attempts: 1, Areas: []string{"c"}, Gates: []task.Gate{
			{Kind: "security-review", Result: task.GatePass},
			{Kind: "test-coverage", Result: task.GateFail, Prompt: "0a1b2c3d4e5f", At: &gateAt, Summary: "no tests for\nthe parser", Findings: "parse.go has no test\nadd one\n"},
		}},
		{Name: "plain", Status: task.StatusReady, Areas: []string{"d"}},
	} {
		if err := task.Save(filepath.Join(tasksDir, tk.Name+".yaml"), tk); err != nil {
			t.Fatal(err)
		}
	}
	return tasksDir
}

var testGates = []string{"security-review", "test-coverage"}

// tasksFor copies each task's gates and keeps a task held at a gate out of the
// commit queue.
func TestTasksForGates(t *testing.T) {
	_, views, queue := tasksFor(writeGatedTasks(t), testGates...)
	if strings.Join(queue, ",") != "cleared" {
		t.Errorf("queue = %v, want [cleared]", queue)
	}
	got := viewsByName(views)
	held := got["held"]
	if held.QueuePos != 0 || len(held.Gates) != 2 || held.Gates[0].Prompt != "d4e5f6a1b2c3" || held.Gates[1].Result != "running" {
		t.Errorf("held = %+v", held)
	}
	if g := got["retried"].Gates[1]; g.Result != "fail" || !g.At.Equal(gateAt) || g.Findings != "parse.go has no test\nadd one\n" {
		t.Errorf("retried gate = %+v", g)
	}
	if got["plain"].Gates != nil {
		t.Errorf("plain gates = %+v", got["plain"].Gates)
	}
	// Without the project's gates the queue is as before.
	if _, _, q := tasksFor(writeGatedTasks(t)); strings.Join(q, ",") != "held,cleared" {
		t.Errorf("ungated queue = %v", q)
	}
}

func TestTaskRowHintsGates(t *testing.T) {
	_, views, _ := tasksFor(writeGatedTasks(t), testGates...)
	got := viewsByName(views)
	for name, want := range map[string]string{
		"cleared": "queue #1",
		"held":    "gate test-coverage running (2/2)",
		"retried": "gate test-coverage failed: no tests for the parser (attempt 2/4)",
		"plain":   "",
	} {
		if h := taskRowHint(got[name], ""); h != want {
			t.Errorf("%s hint = %q, want %q", name, h, want)
		}
	}
	// A committed task keeps its all-pass record but shows no hint for it.
	done := got["cleared"]
	done.Status, done.QueuePos = task.StatusCommitted, 0
	if h := taskRowHint(done, ""); h != "" {
		t.Errorf("committed hint = %q", h)
	}
}

func TestTaskViewFormattedGates(t *testing.T) {
	_, views, _ := tasksFor(writeGatedTasks(t), testGates...)
	got := viewsByName(views)
	out := ansi.Strip(strings.Join(taskViewFormatted(got["retried"], views, 100, gateAt.Add(time.Hour)), "\n"))
	for _, want := range []string{"Gates", "• security-review  pass", "• test-coverage  fail  prompt 0a1b2c3d4e5f", "(1h ago)",
		"    no tests for", "    parse.go has no test", "    add one"} {
		if !strings.Contains(out, want) {
			t.Errorf("formatted view missing %q:\n%s", want, out)
		}
	}
	if out := ansi.Strip(strings.Join(taskViewFormatted(got["plain"], views, 100, gateAt), "\n")); strings.Contains(out, "\nGates\n") {
		t.Errorf("an ungated task shows a Gates section:\n%s", out)
	}
}

// A change to a task's gates is a change to its view.
func TestTaskViewEqualGates(t *testing.T) {
	a := TaskView{Name: "x", Gates: []TaskGate{{Kind: "k", Result: "running"}}}
	b := a
	b.Gates = []TaskGate{{Kind: "k", Result: "pass"}}
	if taskViewEqual(a, b) {
		t.Error("gate result change not seen")
	}
	b.Gates = []TaskGate{{Kind: "k", Result: "running"}}
	if !taskViewEqual(a, b) {
		t.Error("equal gates reported different")
	}
}

// The API backend maps a task resource's gates onto the view.
func TestTaskViewOfGates(t *testing.T) {
	var w wireTask
	body := `{"name":"t","status":"ready","gates":[{"kind":"lint","result":"fail","prompt":"abc","at":"2026-12-22T10:04:00Z","summary":"s","findings":"f\n"},{"kind":"b","result":"pending"}]}`
	if err := json.Unmarshal([]byte(body), &w); err != nil {
		t.Fatal(err)
	}
	v := taskViewOf(&w, nil)
	want := []TaskGate{{Kind: "lint", Result: "fail", Prompt: "abc", At: gateAt, Summary: "s", Findings: "f\n"}, {Kind: "b", Result: "pending"}}
	if len(v.Gates) != 2 || !v.Gates[0].equal(want[0]) || !v.Gates[1].equal(want[1]) {
		t.Errorf("gates = %+v, want %+v", v.Gates, want)
	}
	if v := taskViewOf(&wireTask{Name: "u", Gates: nil}, nil); v.Gates != nil {
		t.Errorf("ungated = %+v", v.Gates)
	}
}
