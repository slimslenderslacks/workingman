package daemon

import (
	"os"

	"github.com/slimslenderslacks/work/internal/control"
)

// ensureIntakeDir makes sure the project's intake/ directory exists beside its
// project.yaml, so it is always there for new and already-known projects
// alike. Idempotent; an existing directory (and its contents) is left alone.
func (d *Daemon) ensureIntakeDir(projectPath string) {
	if err := os.MkdirAll(control.IntakeDir(projectPath), 0o755); err != nil {
		d.audit.Log("intake_dir_error", "path", projectPath, "err", err.Error())
	}
}
