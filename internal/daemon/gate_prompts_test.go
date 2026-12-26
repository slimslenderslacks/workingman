package daemon

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/task"
)

// A retry is told the gates that failed or blocked its last attempt, and no
// others (docs/proposals/agent-extensibility.md M.3).
func TestFailedGates(t *testing.T) {
	tk := &task.Task{Gates: []task.Gate{
		{Kind: "lint", Result: task.GatePass},
		{Kind: "security-review", Result: task.GateFail, Summary: "s", Findings: "f"},
		{Kind: "license", Result: task.GateBlock, Summary: "b"},
		{Kind: "test-coverage", Result: task.GatePending},
	}}
	got := failedGates(tk)
	if len(got) != 2 || got[0].Kind != "security-review" || got[0].Findings != "f" || got[1].Kind != "license" {
		t.Errorf("failedGates = %+v", got)
	}
	if got := failedGates(&task.Task{}); got != nil {
		t.Errorf("failedGates of an ungated task = %+v, want nil", got)
	}
}

// The wolf is told the gate results of failed and blocked tasks, and of a
// task a gate blocked at success; not those of tasks the gates did not stop.
func TestGatedTasks(t *testing.T) {
	dir := t.TempDir()
	save := func(name string, st task.Status, gates ...task.Gate) {
		mustSaveTask(t, filepath.Join(dir, name+".yaml"), &task.Task{Name: name, Status: st, Gates: gates})
	}
	save("failed", task.StatusFailed, task.Gate{Kind: "review", Result: task.GateFail, Summary: "no tests"})
	save("held", task.StatusSuccess, task.Gate{Kind: "review", Result: task.GateBlock, Summary: "ask a human"})
	save("passing", task.StatusSuccess, task.Gate{Kind: "review", Result: task.GateRunning})
	save("retrying", task.StatusReady, task.Gate{Kind: "review", Result: task.GateFail})
	save("plain", task.StatusFailed)

	got := gatedTasks(dir)
	var names []string
	for _, g := range got {
		names = append(names, g.Name+":"+g.Status+":"+g.Gates[0].Result+":"+g.Gates[0].Summary)
		if g.Path != filepath.Join(dir, g.Name+".yaml") {
			t.Errorf("%s path = %q", g.Name, g.Path)
		}
	}
	if want := []string{"failed:failed:fail:no tests", "held:success:block:ask a human"}; !reflect.DeepEqual(names, want) {
		t.Errorf("gatedTasks = %v, want %v", names, want)
	}
	if got := gatedTasks(t.TempDir()); got != nil {
		t.Errorf("gatedTasks of an empty dir = %+v", got)
	}
}
