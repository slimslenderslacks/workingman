package tui

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/project"
)

func TestCommandPickerMergeSetsMergeNow(t *testing.T) {
	root := t.TempDir()
	m, projPath := selectProject(t, root, "widget")

	m, _ = runProjectCommand(t, m, "merge")

	if m.mode != modeNormal {
		t.Errorf("`merge` should not open a modal; mode = %v", m.mode)
	}
	if !strings.Contains(m.statusMsg, "upstream") || !strings.Contains(m.statusMsg, "widget") {
		t.Errorf("statusMsg = %q, want it to confirm the upstream check", m.statusMsg)
	}
	p, err := project.Load(projPath)
	if err != nil {
		t.Fatalf("loading project: %v", err)
	}
	if !p.MergeNow {
		t.Errorf("MergeNow = false, want true")
	}
	if p.UpdatedBy != project.WriterAgent {
		t.Errorf("project updated_by = %q, want agent", p.UpdatedBy)
	}
}

func TestCommandPickerMergeWithoutSelectionSurfacesError(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m = focusProjectsPane(t, m)
	m, _ = runProjectCommand(t, m, "merge")

	if !strings.Contains(m.statusMsg, "no work stream") {
		t.Errorf("statusMsg = %q, want it to explain no work stream is selected", m.statusMsg)
	}
}

func TestRequestMergeWithoutProjectErrors(t *testing.T) {
	if _, err := requestMerge(""); err == nil {
		t.Errorf("requestMerge(\"\") should error")
	}
}
