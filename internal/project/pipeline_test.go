package project

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// pipeline: parses all four hook lists; only task_gates is read, through
// TaskGates, which drops blanks and repeats.
func TestPipelineParse(t *testing.T) {
	p, err := Parse("p", []byte(`description: x
pipeline:
  task_gates:
    - security-review
    - ""
    - test-coverage
    - security-review
  after_plan: [plan-critic]
  after_integrate: [release-notes]
  before_idle: [final-check]
`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.TaskGates(), []string{"security-review", "test-coverage"}; !reflect.DeepEqual(got, want) {
		t.Errorf("TaskGates = %v, want %v", got, want)
	}
	pl := p.Pipeline
	if !reflect.DeepEqual(pl.AfterPlan, []string{"plan-critic"}) || !reflect.DeepEqual(pl.AfterIntegrate, []string{"release-notes"}) || !reflect.DeepEqual(pl.BeforeIdle, []string{"final-check"}) {
		t.Errorf("project hooks = %+v", pl)
	}
	w := p.Warnings()
	if len(w) != 2 || !strings.Contains(w[0], "blank") || !strings.Contains(w[1], `"security-review" more than once`) {
		t.Errorf("Warnings = %q", w)
	}
}

// No pipeline (absent or empty) means no gates, no warnings, and nothing new
// written on Save.
func TestPipelineAbsent(t *testing.T) {
	for _, src := range []string{"description: x\n", "description: x\npipeline: {}\n"} {
		p, err := Parse("p", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if g := p.TaskGates(); g != nil {
			t.Errorf("%q: TaskGates = %v, want nil", src, g)
		}
		if w := p.Warnings(); len(w) != 0 {
			t.Errorf("%q: Warnings = %q", src, w)
		}
	}
	path := filepath.Join(t.TempDir(), FileName)
	if err := Save(path, &Project{Description: "x"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "pipeline") {
		t.Errorf("absent pipeline written:\n%s", data)
	}
}

func TestPipelineRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	in := &Project{Description: "x", Pipeline: &Pipeline{TaskGates: []string{"a", "b"}, AfterPlan: []string{"c"}}}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.Pipeline, in.Pipeline) {
		t.Errorf("Pipeline = %+v, want %+v", out.Pipeline, in.Pipeline)
	}
}
