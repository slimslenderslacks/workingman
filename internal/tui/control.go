package tui

import (
	"errors"

	"github.com/slimslenderslacks/work/internal/control"
)

// The project-file writes behind :stop, :start, :wolf, :review, :merge, :cleanup,
// :hide and :show live in internal/control, together with their
// preconditions and refusal text, so every front end refuses the same actions
// with the same words. These wrappers keep the TUI's names for them;
// fileActions is the file backend's [ProjectActions] over them.

func projectDisplayName(path string) string { return control.DisplayName(path) }

func requestStop(projectPath string) (string, error)  { return control.Stop(projectPath) }
func requestStart(projectPath string) (string, error) { return control.Start(projectPath) }
func summonWolf(projectPath string) (string, error)   { return control.SummonWolf(projectPath) }
func requestCleanup(projectPath string) (string, error) {
	return control.Cleanup(projectPath)
}
func requestHide(projectPath string) (string, error) { return control.Hide(projectPath) }
func requestShow(projectPath string) (string, error) { return control.Show(projectPath) }

func requestMerge(projectPath string) (string, error) { return control.Merge(projectPath) }

func requestReview(projectPath string) (name string, kicked bool, err error) {
	return control.Review(projectPath)
}

// errNoPostOffice is the file backend's Claim with no store open.
var errNoPostOffice = errors.New("no post-office store")

// fileActions writes the project files through internal/control.
type fileActions struct{}

func (fileActions) Stop(p string) (string, error)       { return requestStop(p) }
func (fileActions) Start(p string) (string, error)      { return requestStart(p) }
func (fileActions) SummonWolf(p string) (string, error) { return summonWolf(p) }
func (fileActions) Review(p string) (string, bool, error) {
	return requestReview(p)
}
func (fileActions) Merge(p string) (string, error)   { return requestMerge(p) }
func (fileActions) Cleanup(p string) (string, error) { return requestCleanup(p) }
func (fileActions) Hide(p string) (string, error)    { return requestHide(p) }
func (fileActions) Show(p string) (string, error)    { return requestShow(p) }

// projectActions is where the model sends work-stream writes: the backend
// Run wired in, else (models built in tests) the project files directly.
func (m model) projectActions() ProjectActions {
	if m.actions != nil {
		return m.actions
	}
	return fileActions{}
}
