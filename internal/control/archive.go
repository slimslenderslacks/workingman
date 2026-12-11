package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// WorkspaceRemover is the sliver of workspace.Manager [Archive] needs: tearing
// down the wsp workspace belonging to the work stream being archived, plus
// resolving where that workspace lives so the orchestrator's own `.orch`
// control directory can be cleared out of it first. Narrowing it to those two
// methods keeps callers decoupled from the concrete wsp driver and lets tests
// substitute a fake that records the branch it was asked to remove.
type WorkspaceRemover interface {
	Path(branch string) (string, error)
	Remove(ctx context.Context, branch string, force bool) error
}

// archiveWorkspaceTimeout bounds each worktree and `wsp rm` shell-out. The
// TUI runs the archive inline on its UI goroutine, so a wedged wsp would
// otherwise freeze it.
const archiveWorkspaceTimeout = 30 * time.Second

// BackupRoot is the archive destination root for a workspace root: the
// sibling "<root>.backup" directory (e.g. ~/orch -> ~/orch.backup).
func BackupRoot(root string) string {
	if root == "" {
		return ""
	}
	return filepath.Clean(root) + ".backup"
}

// now is the clock [ArchiveDirName] stamps archives with; tests replace it to
// make the suffix deterministic.
var now = time.Now

// SetClock replaces the clock archives are stamped with and returns a function
// that restores the previous one. It exists so tests (here and in the TUI) can
// make the suffix deterministic.
func SetClock(clock func() time.Time) (restore func()) {
	prev := now
	now = clock
	return func() { now = prev }
}

// archiveTimeLayout is the UTC timestamp appended to an archived directory
// name: sortable and filesystem-safe (e.g. 20261202-190330).
const archiveTimeLayout = "20060102-150405"

// ArchiveDirName is the directory name an archive of the project called name
// gets: "<name>-<YYYYMMDD-HHMMSS>" in UTC (e.g. temp -> temp-20261202-190330).
func ArchiveDirName(name string) string {
	return name + "-" + now().UTC().Format(archiveTimeLayout)
}

// ArchiveDest is the path Archive moves the project called name to under
// root's backup root: <root>.backup/<name>-<YYYYMMDD-HHMMSS>. If that path
// already exists (two archives within the same second), "-2", "-3", ... is
// appended until the path is free, so an earlier archive is never overwritten
// or merged into.
func ArchiveDest(root, name string) (string, error) {
	base := filepath.Join(BackupRoot(root), ArchiveDirName(name))
	dest := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(dest); os.IsNotExist(err) {
			return dest, nil
		} else if err != nil {
			return "", err
		}
		dest = fmt.Sprintf("%s-%d", base, i)
	}
}

// LoadArchivable loads the project at projectPath and reports whether it may be
// archived at all. Only a work stream the cleanup agent has already finished —
// `archive: true` in its project.yaml — is eligible; anything else is a
// refusal, including a project file that won't load (we can't tell whether it
// was cleaned up, so we don't touch it). Callers turn the error into a status
// message, so the wording is user-facing and points at the next step.
func LoadArchivable(projectPath string) (*project.Project, error) {
	if projectPath == "" {
		return nil, errors.New("no work stream selected")
	}
	p, err := project.Load(projectPath)
	if err != nil {
		return nil, err
	}
	if !p.Archive {
		return nil, fmt.Errorf("%s has not been cleaned up — run :cleanup first", DisplayName(projectPath))
	}
	return p, nil
}

// Archive moves the project whose project.yaml is at projectPath out of the
// workspace root and into the sibling backup root, renaming its directory
// with a UTC timestamp suffix (e.g. ~/orch/weather-tui ->
// ~/orch.backup/weather-tui-20261202-190330; see [ArchiveDest]), and removes the
// project's wsp workspace along the way. Because it's a move, the project
// leaves the workspace root immediately and the daemon's project scan drops the
// entry on its next pass — no explicit cleanup needed.
//
// Only a cleaned-up project (`archive: true`) is archivable; see LoadArchivable.
//
// Archiving a name that was archived before succeeds: the timestamp (plus a
// numeric suffix on a same-second collision) keeps every archive distinct, so a
// prior backup is never clobbered. Archive returns the final destination path;
// callers must report that, not a name derived from the project. It only archives a direct child of the configured root
// so a bad selection can't move an arbitrary directory.
//
// Ordering and failure policy: every validation runs first, then the workspace
// is torn down — its task worktrees and the project's `wm/` refs first
// (removeTaskWorktrees), then its `.orch` directory, then the workspace itself
// — and only then does the project directory move. Doing the removals first
// means a failure there aborts the archive with the project still in its
// original place — nothing is lost and the user can retry once wsp is healthy —
// whereas moving first would leave a half-archived work stream whose workspace
// still exists. Removal errors are returned rather than swallowed. wsp is nil
// when no workspace manager is wired in (standalone `orch tui`); both removals
// are skipped then, as they are for a project with no `branch`.
func Archive(root, projectPath string, wsp WorkspaceRemover) (string, error) {
	if root == "" {
		return "", errors.New("no orch root configured")
	}
	if projectPath == "" {
		return "", errors.New("no project selected")
	}
	p, err := LoadArchivable(projectPath)
	if err != nil {
		return "", err
	}
	projectDir := filepath.Dir(projectPath)
	name := filepath.Base(projectDir)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("refusing to archive %q", projectDir)
	}
	if filepath.Dir(projectDir) != filepath.Clean(root) {
		return "", fmt.Errorf("%s is not a project under %s", projectDir, root)
	}
	backupRoot := BackupRoot(root)
	dest, err := ArchiveDest(root, name)
	if err != nil {
		return "", err
	}
	if wsp != nil && p.Branch != "" {
		if err := removeTaskWorktrees(wsp, p.Branch); err != nil {
			return "", fmt.Errorf("workspace %s: task worktrees not removed (%v); %s left in place", p.Branch, err, name)
		}
		if err := removeWorkspaceOrch(wsp, p.Branch); err != nil {
			return "", fmt.Errorf("workspace %s: .orch not removed (%v); %s left in place", p.Branch, err, name)
		}
		ctx, cancel := context.WithTimeout(context.Background(), archiveWorkspaceTimeout)
		defer cancel()
		// force=true: the cleanup task (archive: true) has already validated the
		// workspace is ready to be removed, so bypass wsp's unmerged/pending-changes
		// guard rather than have it block the archive.
		if err := wsp.Remove(ctx, p.Branch, true); err != nil {
			return "", fmt.Errorf("workspace %s not removed (%v); %s left in place", p.Branch, err, name)
		}
	}
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(projectDir, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// removeTaskWorktrees deletes the project's per-task worktrees and refs from
// every repo of its wsp workspace (docs/explanation/parallel-task-worktrees.md X6): each
// worktree under .worktrees/, then refs/heads/wm/<branch>/* and
// refs/wm/<branch>/*, through worktree.Manager.RemoveProject — the helper the
// daemon's cleanup uses too, so the two agree on paths and ref names. The refs
// go explicitly, rather than with the workspace, because a repo dir that is a
// worktree of a shared mirror keeps its refs in the mirror, where `wsp rm`
// would leave them.
//
// The archive agent has already reported any unintegrated work they held
// (archive: true), so this deletes it. A workspace wsp cannot resolve, or one
// that does not exist, has nothing to remove; repo dirs without a .git are
// skipped.
func removeTaskWorktrees(wsp WorkspaceRemover, branch string) error {
	root, err := wsp.Path(branch)
	if err != nil || root == "" {
		return nil
	}
	repos, err := worktree.GitRepos(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), archiveWorkspaceTimeout)
	defer cancel()
	return worktree.Manager{}.RemoveProject(ctx, root, branch, repos)
}

// removeWorkspaceOrch deletes the `.orch` directory at the root of the wsp
// workspace for branch — the orchestrator's own control directory (agent
// instructions and context), not repo content. It runs before the workspace
// itself is removed so wsp never has to step over it or leave it behind.
//
// The workspace is keyed on the project's `branch`, exactly as the wsp removal
// that follows is. Nothing to do is not an error: a branchless project, a branch
// wsp cannot resolve (there is then no workspace to clean, and the removal that
// follows is a no-op for it too), or a workspace with no `.orch` directory all
// return nil. A resolved root that is the filesystem root is refused rather than
// trusted, so a bad wsp answer can't turn into `rm -rf /.orch`.
func removeWorkspaceOrch(wsp WorkspaceRemover, branch string) error {
	if wsp == nil || branch == "" {
		return nil
	}
	root, err := wsp.Path(branch)
	if err != nil || root == "" {
		return nil
	}
	root = filepath.Clean(root)
	if root == string(filepath.Separator) || root == "." {
		return fmt.Errorf("refusing to clean .orch under %q", root)
	}
	dir := filepath.Join(root, ".orch")
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.RemoveAll(dir)
}

// ErrBackupDirNotEmpty is returned by [RemoveDispatchBackupDir] when the
// directory it was asked to remove holds something. Nothing writes there
// today, so contents are unexpected and are never deleted.
var ErrBackupDirNotEmpty = errors.New("backup dir not empty")

// DispatchBackupDir is the directory the daemon creates for an archive
// agent's backup mount: BackupRoot of the project directory, i.e.
// <root>/<name>.backup beside the project in the orch root. It is not where
// [Archive] puts the project (that is BackupRoot(root)), so once the archive
// has succeeded it is a leftover; see [RemoveDispatchBackupDir].
func DispatchBackupDir(projectDir string) string {
	return BackupRoot(projectDir)
}

// RemoveDispatchBackupDir removes dir, a [DispatchBackupDir], if it is an
// empty directory. It reports whether it removed anything: a dir that does not
// exist is (false, nil); one with contents is left alone and reported as
// [ErrBackupDirNotEmpty]; a path that is not a directory is an error. os.Remove
// refuses a non-empty directory, so an entry that lands between the check and
// the removal is never deleted either.
func RemoveDispatchBackupDir(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(entries) > 0 {
		return false, fmt.Errorf("%s: %w (%d entries)", dir, ErrBackupDirNotEmpty, len(entries))
	}
	if err := os.Remove(dir); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// archiveSuffix matches what [ArchiveDest] appends to a project name:
// -<YYYYMMDD-HHMMSS>, plus -<n> on a same-second collision.
var archiveSuffix = regexp.MustCompile(`^-\d{8}-\d{6}(-\d+)?$`)

// HasArchive reports whether root's backup root holds an archive of the
// project called name (<root>.backup/<name>-<YYYYMMDD-HHMMSS>[-n]). The
// suffix is matched exactly, so an archive of "foo-bar" does not count as one
// of "foo".
func HasArchive(root, name string) bool {
	entries, err := os.ReadDir(BackupRoot(root))
	if err != nil {
		return false
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), name)
		if ok && e.IsDir() && archiveSuffix.MatchString(rest) {
			return true
		}
	}
	return false
}

// DispatchBackupLeftovers lists the [DispatchBackupDir]s directly under root
// whose project has been archived ([HasArchive]): <root>/<name>.backup
// directories left by archives that ran before the daemon removed them. It
// does not look inside them; [RemoveDispatchBackupDir] removes only the empty
// ones.
func DispatchBackupLeftovers(root string) ([]string, error) {
	if root == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".backup")
		if !ok || name == "" || !e.IsDir() {
			continue
		}
		if HasArchive(root, name) {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out, nil
}
