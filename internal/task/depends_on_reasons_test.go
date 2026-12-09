package task

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestDependsOnReasonsAbsent: a task file without the field (every file that
// pre-dates it) loads with no reasons and saves without the key.
func TestDependsOnReasonsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.yaml")
	if err := writeRaw(path, "name: b\ndepends_on:\n  - a\nstatus: ready\n"); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	tk, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(tk.DependsOn, []string{"a"}) {
		t.Errorf("DependsOn = %v, want [a]", tk.DependsOn)
	}
	if tk.DependsOnReasons != nil {
		t.Errorf("DependsOnReasons = %v, want nil", tk.DependsOnReasons)
	}
	if err := Save(path, tk); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "depends_on_reasons") {
		t.Errorf("absent depends_on_reasons should stay absent; got:\n%s", data)
	}

	// An explicitly empty map is written the same way: no key.
	tk.DependsOnReasons = map[string]string{}
	if err := Save(path, tk); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "depends_on_reasons") {
		t.Errorf("empty depends_on_reasons should be omitted; got:\n%s", data)
	}
}

// TestDependsOnReasonsRoundTrip: reasons written by the planner load and save
// intact, including one for a name not in depends_on (kept, not rejected).
func TestDependsOnReasonsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tui-task-graph.yaml")
	raw := `name: tui-task-graph
depends_on:
  - tui-task-viewer
depends_on_reasons:
  tui-task-viewer: documents the viewer's keys
  gone-task: dropped dependency
status: ready
`
	if err := writeRaw(path, raw); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	tk, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := map[string]string{
		"tui-task-viewer": "documents the viewer's keys",
		"gone-task":       "dropped dependency",
	}
	if !reflect.DeepEqual(tk.DependsOnReasons, want) {
		t.Fatalf("DependsOnReasons = %v, want %v", tk.DependsOnReasons, want)
	}
	if !reflect.DeepEqual(tk.DependsOn, []string{"tui-task-viewer"}) {
		t.Errorf("DependsOn = %v, want [tui-task-viewer]", tk.DependsOn)
	}

	if err := Save(path, tk); err != nil {
		t.Fatalf("Save: %v", err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reflect.DeepEqual(again.DependsOnReasons, want) {
		t.Errorf("after round-trip DependsOnReasons = %v, want %v", again.DependsOnReasons, want)
	}
}

// TestDependsOnReasonsSurviveStatusRewrite: the daemon rewrites status and
// attempts through Update; that must not drop the planner's reasons.
func TestDependsOnReasonsSurviveStatusRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.yaml")
	if err := Save(path, &Task{
		Name:             "b",
		DependsOn:        []string{"a"},
		DependsOnReasons: map[string]string{"a": "needs a's API"},
		Status:           StatusReady,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := Update(path, func(cur *Task) bool {
		cur.Status = StatusFailed
		cur.Attempts++
		cur.FailureReason = "boom"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != StatusFailed || got.Attempts != 1 {
		t.Errorf("status/attempts = %s/%d, want failed/1", got.Status, got.Attempts)
	}
	if want := map[string]string{"a": "needs a's API"}; !reflect.DeepEqual(got.DependsOnReasons, want) {
		t.Errorf("DependsOnReasons = %v, want %v", got.DependsOnReasons, want)
	}
}
