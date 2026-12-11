package daemon

import (
	"errors"
	"log"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/project"
)

// removeDispatchBackupDir drops the dispatch backup dir of an archived project
// (control.DispatchBackupDir, <root>/<name>.backup): the archive agent's backup
// mount, which launchArchiveAgent created and the watcher picked up, and which
// the archive itself never uses — the project went to <root>.backup/. Its watch
// goes first, so the removal is not handled as an event. Only an empty dir is
// removed. One with contents is kept, with a warning on the daemon log and an
// archive_backup_dir_kept audit event, since something unexpected wrote there.
// projectPath is the archived project's former project.yaml, for the audit.
func (d *Daemon) removeDispatchBackupDir(projectPath, dir string) {
	if dir == "" {
		return
	}
	_ = d.watcher.Remove(dir)
	removed, err := control.RemoveDispatchBackupDir(dir)
	switch {
	case errors.Is(err, control.ErrBackupDirNotEmpty):
		log.Printf("warning: archive backup dir %s is not empty; leaving it in place", dir)
		d.audit.Log("archive_backup_dir_kept", "path", projectPath, "dir", dir, "reason", err.Error())
	case err != nil:
		d.audit.Log("archive_backup_dir_error", "path", projectPath, "dir", dir, "error", err.Error())
	case removed:
		d.audit.Log("archive_backup_dir_removed", "path", projectPath, "dir", dir)
	}
}

// sweepDispatchBackupDirs removes the dispatch backup dirs archives left in
// root before removeDispatchBackupDir existed: each <root>/<name>.backup with an
// archive of <name> in <root>.backup/ (control.DispatchBackupLeftovers), if it
// is empty. It runs at startup before root is watched, under the same rules as
// removeDispatchBackupDir, one audit event per dir. A dir whose project has no
// archive is not a leftover — that archive may still be pending or have failed
// — and is not touched.
func (d *Daemon) sweepDispatchBackupDirs(root string) {
	dirs, err := control.DispatchBackupLeftovers(root)
	if err != nil {
		d.audit.Log("archive_backup_sweep_error", "root", root, "error", err.Error())
		return
	}
	for _, dir := range dirs {
		projectDir := strings.TrimSuffix(dir, ".backup")
		d.removeDispatchBackupDir(filepath.Join(projectDir, project.FileName), dir)
	}
}
