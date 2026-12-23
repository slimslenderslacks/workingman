package task

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestGatesRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 22, 10, 4, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "t.yaml")
	in := &Task{Name: "t", Status: StatusSuccess, Model: ModelDefault, Gates: []Gate{
		{Kind: "security-review", Result: GatePass, Prompt: "d4e5f6a1b2c3", At: &at},
		{Kind: "test-coverage", Result: GateFail, At: &at, Summary: "no tests", Findings: "add tests\n"},
		{Kind: "lint", Result: GatePending},
	}}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.Gates, in.Gates) {
		t.Errorf("Gates = %+v, want %+v", out.Gates, in.Gates)
	}
}

func TestGatesOmittedWhenEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	if err := Save(path, &Task{Name: "t", Status: StatusReady}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "gates") {
		t.Errorf("empty gates written:\n%s", data)
	}
}

// An unknown result loads (the file stays readable) but never counts as pass.
func TestGateUnknownResultLoads(t *testing.T) {
	tk, err := Parse("t", []byte("name: t\nstatus: success\ngates:\n  - kind: a\n    result: maybe\n"))
	if err != nil {
		t.Fatal(err)
	}
	if tk.Gates[0].Result.Valid() || tk.GatesPassed([]string{"a"}) {
		t.Errorf("unknown result treated as valid/pass: %+v", tk.Gates)
	}
}

func TestGatesPassedAndNextGate(t *testing.T) {
	tk := &Task{Gates: []Gate{{Kind: "a", Result: GatePass}, {Kind: "b", Result: GateRunning}}}
	if !tk.GatesPassed(nil) || tk.NextGate(nil) != "" {
		t.Error("no configured gates must pass")
	}
	if !tk.GatesPassed([]string{"a"}) {
		t.Error("a passed")
	}
	if tk.GatesPassed([]string{"a", "b"}) || tk.NextGate([]string{"a", "b"}) != "b" {
		t.Error("b still running")
	}
	if tk.GatesPassed([]string{"c"}) || tk.NextGate([]string{"a", "c", "b"}) != "c" {
		t.Error("a configured gate with no entry is pending")
	}
	if (&Task{}).GatesPassed([]string{"a"}) {
		t.Error("a task with no gates block is held when gates are configured")
	}
}

func TestResetGates(t *testing.T) {
	at := time.Now()
	tk := &Task{Gates: []Gate{{Kind: "a", Result: GateFail, At: &at, Prompt: "v1", Summary: "s", Findings: "f"}, {Kind: "old", Result: GatePass}}}
	if !tk.ResetGates([]string{"a", "b"}) {
		t.Fatal("ResetGates reported no change")
	}
	want := []Gate{{Kind: "a", Result: GatePending}, {Kind: "b", Result: GatePending}}
	if !reflect.DeepEqual(tk.Gates, want) {
		t.Errorf("Gates = %+v, want %+v", tk.Gates, want)
	}
	if tk.ResetGates([]string{"a", "b"}) {
		t.Error("second ResetGates reported a change")
	}
	if !tk.ResetGates(nil) || tk.Gates != nil {
		t.Errorf("ResetGates(nil) = %+v", tk.Gates)
	}
}

func TestSetGate(t *testing.T) {
	at := time.Date(2026, 12, 22, 10, 4, 0, 0, time.UTC)
	tk := &Task{}
	tk.ResetGates([]string{"a", "b"})
	if !tk.SetGate("a", GateRunning, "v1", at, "ignored", "ignored") {
		t.Fatal("no change")
	}
	if g := tk.Gate("a"); g.Result != GateRunning || g.Prompt != "v1" || !g.At.Equal(at) || g.Summary != "" || g.Findings != "" {
		t.Errorf("running entry = %+v", g)
	}
	if tk.SetGate("a", GateRunning, "v1", at, "", "") {
		t.Error("identical SetGate reported a change")
	}
	tk.SetGate("b", GateFail, "v2", at, "missing tests", "details")
	if g := tk.Gate("b"); g.Result != GateFail || g.Summary != "missing tests" || g.Findings != "details" {
		t.Errorf("fail entry = %+v", g)
	}
	tk.SetGate("c", GatePass, "", time.Time{}, "", "")
	if len(tk.Gates) != 3 || tk.Gates[2].Kind != "c" || tk.Gates[2].At != nil {
		t.Errorf("new kind not appended: %+v", tk.Gates)
	}
	if f := tk.FailedGates(); len(f) != 1 || f[0].Kind != "b" {
		t.Errorf("FailedGates = %+v", f)
	}
	// FailedGates returns copies.
	tk.FailedGates()[0].Summary = "x"
	if tk.Gate("b").Summary != "missing tests" {
		t.Error("FailedGates aliased the task's entries")
	}
}

func TestResetRunningGatesAndPrune(t *testing.T) {
	at := time.Now()
	tk := &Task{Gates: []Gate{
		{Kind: "a", Result: GatePass, At: &at, Prompt: "v"},
		{Kind: "b", Result: GateRunning, At: &at},
		{Kind: "c", Result: GateFail, Summary: "s", Findings: "f"},
	}}
	if !tk.ResetRunningGates() || tk.Gates[1].Result != GatePending || tk.Gates[1].At != nil || tk.Gates[0].Result != GatePass {
		t.Errorf("ResetRunningGates: %+v", tk.Gates)
	}
	if tk.ResetRunningGates() {
		t.Error("second ResetRunningGates reported a change")
	}
	if !tk.PruneGateFindings() || tk.Gates[2].Summary != "" || tk.Gates[2].Findings != "" || tk.Gates[2].Result != GateFail || tk.Gates[0].Prompt != "v" {
		t.Errorf("PruneGateFindings: %+v", tk.Gates)
	}
	if tk.PruneGateFindings() {
		t.Error("second PruneGateFindings reported a change")
	}
}

func TestCapGateFindings(t *testing.T) {
	if s := "short"; CapGateFindings(s) != s {
		t.Error("short findings changed")
	}
	long := strings.Repeat("é", MaxGateFindings) + "END"
	got := CapGateFindings(long)
	if len(got) > MaxGateFindings || !strings.HasPrefix(got, gateFindingsTruncated) || !strings.HasSuffix(got, "END") || !utf8.ValidString(got) {
		t.Errorf("capped findings: len %d, valid %v, prefix %q", len(got), utf8.ValidString(got), got[:20])
	}
	tk := &Task{}
	tk.SetGate("a", GateFail, "", time.Time{}, "s", long)
	if len(tk.Gate("a").Findings) > MaxGateFindings {
		t.Error("SetGate did not cap findings")
	}
}
