package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/project"
)

// fakeWspRemover stands in for the real wsp manager so archive tests never
// shell out. It records every branch it was asked to remove and can be told to
// fail, which is how the partial-failure path is exercised.
//
// root, when set, is the stub workspace root: Path resolves a branch to
// <root>/<branch>, the same shape workspace.StubManager uses, so tests can put a
// real `.orch` directory on disk and watch it go. Left empty, Path fails and the
// `.orch` cleanup is skipped.
type fakeWspRemover struct {
	root     string
	branches []string
	forced   []bool
	err      error
	// removeHook runs inside Remove, before the recorded result, so a test can
	// observe the state of the workspace at the moment wsp is asked to tear it
	// down — that is how the `.orch`-first ordering is pinned down.
	removeHook func(branch string)
}

func (f *fakeWspRemover) Path(branch string) (string, error) {
	if f.root == "" || branch == "" {
		return "", errors.New("no workspace root")
	}
	return filepath.Join(f.root, branch), nil
}

func (f *fakeWspRemover) Remove(ctx context.Context, branch string, force bool) error {
	if f.removeHook != nil {
		f.removeHook(branch)
	}
	f.branches = append(f.branches, branch)
	f.forced = append(f.forced, force)
	return f.err
}

// writeProject drops a project.yaml for a work stream named name under root
// and returns its path. archive mirrors the cleanup agent's `archive: true`
// marker, which `:archive` requires.
func writeProject(t *testing.T, root, name, branch string, archive bool) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "project.yaml")
	p := &project.Project{
		Description: name,
		Branch:      branch,
		Status:      project.StatusReady,
		Archive:     archive,
	}
	if err := project.SaveAs(path, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestArchiveProjectMovesTree(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "weather-tui", "weather-tui", true)
	projDir := filepath.Dir(projPath)
	if err := os.MkdirAll(filepath.Join(projDir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "tasks", "a.yaml"), []byte("name: a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsp := &fakeWspRemover{}

	if _, err := archiveProject(root, projPath, wsp); err != nil {
		t.Fatalf("archiveProject: %v", err)
	}

	// Original is gone from the workspace root.
	if _, err := os.Stat(projDir); !os.IsNotExist(err) {
		t.Errorf("original project dir still present (err=%v)", err)
	}
	// The whole tree landed under <root>.backup/<name>-<timestamp>.
	dest := archivedDir(t, root, "weather-tui")
	if _, err := os.Stat(filepath.Join(dest, "project.yaml")); err != nil {
		t.Errorf("archived project.yaml missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tasks", "a.yaml")); err != nil {
		t.Errorf("archived task file missing: %v", err)
	}
	// The wsp workspace went with it, keyed on the project's branch.
	if len(wsp.branches) != 1 || wsp.branches[0] != "weather-tui" {
		t.Errorf("wsp removals = %v, want [weather-tui]", wsp.branches)
	}
}

// writeWorkspace lays out a stub wsp workspace for branch under root: a repo
// directory plus the orchestrator's `.orch` control directory, populated the way
// a dispatched agent leaves it. Returns the workspace root.
func writeWorkspace(t *testing.T, root, branch string) string {
	t.Helper()
	dir := filepath.Join(root, branch)
	if err := os.MkdirAll(filepath.Join(dir, ".orch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".orch", "instructions.md"), []byte("do the thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "widget"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The workspace's `.orch` directory goes before wsp is asked to remove the
// workspace, so wsp never has to step over it — and nothing else in the
// workspace is touched by that cleanup.
func TestArchiveProjectRemovesOrchBeforeWorkspaceRemoval(t *testing.T) {
	root := t.TempDir()
	stubRoot := t.TempDir()
	projPath := writeProject(t, root, "weather-tui", "feat/weather", true)
	wspDir := writeWorkspace(t, stubRoot, "feat/weather")

	var orchAtRemoval, repoAtRemoval bool
	wsp := &fakeWspRemover{root: stubRoot}
	wsp.removeHook = func(string) {
		_, orchErr := os.Stat(filepath.Join(wspDir, ".orch"))
		orchAtRemoval = orchErr == nil
		_, repoErr := os.Stat(filepath.Join(wspDir, "widget"))
		repoAtRemoval = repoErr == nil
	}

	if _, err := archiveProject(root, projPath, wsp); err != nil {
		t.Fatalf("archiveProject: %v", err)
	}

	if orchAtRemoval {
		t.Error(".orch still present when wsp was asked to remove the workspace; it must go first")
	}
	if !repoAtRemoval {
		t.Error(".orch cleanup removed more than .orch — the repo dir was gone before wsp ran")
	}
	if _, err := os.Stat(filepath.Join(wspDir, ".orch")); !os.IsNotExist(err) {
		t.Errorf(".orch survived the archive (err=%v)", err)
	}
	if len(wsp.branches) != 1 || wsp.branches[0] != "feat/weather" {
		t.Errorf("wsp removals = %v, want [feat/weather]", wsp.branches)
	}
	// The cleanup task has already validated the workspace; archive must force
	// the removal so wsp's unmerged/pending-changes guard can't block it.
	if len(wsp.forced) != 1 || !wsp.forced[0] {
		t.Errorf("wsp force flags = %v, want [true]", wsp.forced)
	}
	if _, err := os.Stat(filepath.Join(archivedDir(t, root, "weather-tui"), "project.yaml")); err != nil {
		t.Errorf("archived project missing: %v", err)
	}
}

// A workspace with no `.orch` directory is not an error — the archive carries on
// to the workspace removal and the move.
func TestArchiveProjectSkipsOrchRemovalWhenAbsent(t *testing.T) {
	root := t.TempDir()
	stubRoot := t.TempDir()
	projPath := writeProject(t, root, "bare", "bare", true)
	if err := os.MkdirAll(filepath.Join(stubRoot, "bare", "widget"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsp := &fakeWspRemover{root: stubRoot}

	if _, err := archiveProject(root, projPath, wsp); err != nil {
		t.Fatalf("archiveProject: %v", err)
	}
	if len(wsp.branches) != 1 || wsp.branches[0] != "bare" {
		t.Errorf("wsp removals = %v, want [bare]", wsp.branches)
	}
	if _, err := os.Stat(filepath.Join(archivedDir(t, root, "bare"), "project.yaml")); err != nil {
		t.Errorf("archived project missing: %v", err)
	}
}

// A branch wsp cannot resolve to a path leaves nothing to clean: the archive
// still proceeds (the workspace removal that follows is a no-op for a workspace
// wsp doesn't know about).
func TestArchiveProjectProceedsWhenWorkspacePathUnresolved(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "unknown", "unknown", true)
	wsp := &fakeWspRemover{} // no root: Path fails

	if _, err := archiveProject(root, projPath, wsp); err != nil {
		t.Fatalf("archiveProject: %v", err)
	}
	if len(wsp.branches) != 1 || wsp.branches[0] != "unknown" {
		t.Errorf("wsp removals = %v, want [unknown]", wsp.branches)
	}
	if _, err := os.Stat(filepath.Join(archivedDir(t, root, "unknown"), "project.yaml")); err != nil {
		t.Errorf("archived project missing: %v", err)
	}
}

// rootPathRemover resolves every branch to the filesystem root. A wsp answer
// that absurd must be refused rather than acted on — `/.orch` is not ours to
// delete — and the refusal aborts the archive before anything moves.
type rootPathRemover struct{ fakeWspRemover }

func (r *rootPathRemover) Path(string) (string, error) { return "/", nil }

func TestArchiveProjectRefusesOrchAtFilesystemRoot(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "absurd", "absurd", true)
	wsp := &rootPathRemover{}

	_, err := archiveProject(root, projPath, wsp)
	if err == nil {
		t.Fatal("expected archiveProject to refuse a workspace root of /")
	}
	if !strings.Contains(err.Error(), ".orch") {
		t.Errorf("error should name the .orch cleanup; got %q", err)
	}
	if _, statErr := os.Stat(projPath); statErr != nil {
		t.Errorf("project must be left in place: %v", statErr)
	}
	if len(wsp.branches) != 0 {
		t.Errorf("workspace was removed anyway: %v", wsp.branches)
	}
	if _, statErr := os.Stat(filepath.Join(root+".backup", "absurd")); !os.IsNotExist(statErr) {
		t.Errorf("project should not have moved (err=%v)", statErr)
	}
}

func TestArchiveProjectRefusesWithoutArchiveFlag(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "messy", "messy", false)
	wsp := &fakeWspRemover{}

	_, err := archiveProject(root, projPath, wsp)
	if err == nil {
		t.Fatal("expected archiveProject to refuse a project without archive: true")
	}
	if !strings.Contains(err.Error(), "cleaned up") || !strings.Contains(err.Error(), ":cleanup") {
		t.Errorf("refusal should warn about cleanup and point at :cleanup; got %q", err)
	}
	// Nothing moved and no workspace was touched.
	if _, statErr := os.Stat(projPath); statErr != nil {
		t.Errorf("project should be intact after refused archive: %v", statErr)
	}
	if _, statErr := os.Stat(root + ".backup"); !os.IsNotExist(statErr) {
		t.Errorf("backup root should not exist after refused archive (err=%v)", statErr)
	}
	if len(wsp.branches) != 0 {
		t.Errorf("refused archive removed workspaces %v, want none", wsp.branches)
	}
}

func TestArchiveProjectRefusesUnloadableProject(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "broken")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	projPath := filepath.Join(dir, "project.yaml")
	if err := os.WriteFile(projPath, []byte("description: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsp := &fakeWspRemover{}

	if _, err := archiveProject(root, projPath, wsp); err == nil {
		t.Error("expected archiveProject to refuse a project file it cannot load")
	}
	if _, err := os.Stat(projPath); err != nil {
		t.Errorf("project should be intact after refused archive: %v", err)
	}
	if len(wsp.branches) != 0 {
		t.Errorf("refused archive removed workspaces %v, want none", wsp.branches)
	}
}

func TestArchiveProjectSkipsWorkspaceRemovalWithoutBranch(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "no-branch", "", true)
	wsp := &fakeWspRemover{}

	if _, err := archiveProject(root, projPath, wsp); err != nil {
		t.Fatalf("archiveProject: %v", err)
	}
	if len(wsp.branches) != 0 {
		t.Errorf("branchless project asked wsp to remove %v, want none", wsp.branches)
	}
	if _, err := os.Stat(filepath.Join(archivedDir(t, root, "no-branch"), "project.yaml")); err != nil {
		t.Errorf("project should still have been archived: %v", err)
	}
}

// A failed workspace removal aborts before the move so the project is never
// lost — the caller reports the failure instead.
func TestArchiveProjectAbortsWhenWorkspaceRemovalFails(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "stuck", "stuck", true)
	wsp := &fakeWspRemover{err: errors.New("wsp rm: boom")}

	_, err := archiveProject(root, projPath, wsp)
	if err == nil {
		t.Fatal("expected archiveProject to fail when workspace removal fails")
	}
	if !strings.Contains(err.Error(), "wsp rm: boom") {
		t.Errorf("error should report the removal failure; got %q", err)
	}
	if _, statErr := os.Stat(projPath); statErr != nil {
		t.Errorf("project must be left in place when removal fails: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root+".backup", "stuck")); !os.IsNotExist(statErr) {
		t.Errorf("project should not have moved (err=%v)", statErr)
	}
}

func TestArchiveProjectKeepsExistingArchive(t *testing.T) {
	root := t.TempDir()
	projPath := writeProject(t, root, "dup", "dup", true)
	// A prior archive of the same name already exists.
	prior := filepath.Join(root+".backup", "dup")
	if err := os.MkdirAll(prior, 0o755); err != nil {
		t.Fatal(err)
	}
	wsp := &fakeWspRemover{}

	dest, err := archiveProject(root, projPath, wsp)
	if err != nil {
		t.Fatalf("archiveProject: %v", err)
	}
	if dest == prior || !strings.HasPrefix(filepath.Base(dest), "dup-") {
		t.Errorf("dest = %s, want a timestamp-suffixed dup-* distinct from %s", dest, prior)
	}
	if _, err := os.Stat(filepath.Join(dest, "project.yaml")); err != nil {
		t.Errorf("archived project.yaml missing: %v", err)
	}
	if _, err := os.Stat(prior); err != nil {
		t.Errorf("prior archive should be untouched: %v", err)
	}
}

func TestArchiveProjectRejectsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	// A cleaned-up project that is not a direct child of root.
	elsewhere := filepath.Join(t.TempDir(), "nested")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	projPath := writeProject(t, elsewhere, "outside", "outside", true)
	wsp := &fakeWspRemover{}

	if _, err := archiveProject(root, projPath, wsp); err == nil {
		t.Errorf("expected archiveProject to reject a path outside the root")
	}
	if len(wsp.branches) != 0 {
		t.Errorf("rejected archive removed workspaces %v, want none", wsp.branches)
	}
}

func TestArchiveCommandOpensConfirmModal(t *testing.T) {
	root := t.TempDir()
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.projectRoot = root
	m.wspRemover = &fakeWspRemover{}
	m.projSel = writeProject(t, root, "alpha", "alpha", true)
	m = focusProjectsPane(t, m)

	m, _ = runProjectCommand(t, m, "archive")

	if m.mode != modeConfirmArchive {
		t.Fatalf("after picking `archive`, mode = %v, want modeConfirmArchive", m.mode)
	}
	if m.archiveTarget != m.projSel {
		t.Errorf("archiveTarget = %q, want %q", m.archiveTarget, m.projSel)
	}

	// n cancels without touching disk.
	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = step.(model)
	if m.mode != modeNormal {
		t.Errorf("after n, mode = %v, want modeNormal", m.mode)
	}
	if _, err := os.Stat(m.projSel); err != nil {
		t.Errorf("project should be untouched after cancel: %v", err)
	}
}

// The guard fires before the confirm modal opens: a work stream that hasn't
// been cleaned up never gets a dialog, just a warning on the status line.
func TestArchiveCommandRefusesUncleanedProject(t *testing.T) {
	root := t.TempDir()
	wsp := &fakeWspRemover{}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.projectRoot = root
	m.wspRemover = wsp
	m.projSel = writeProject(t, root, "messy", "messy", false)
	m = focusProjectsPane(t, m)

	m, _ = runProjectCommand(t, m, "archive")

	if m.mode != modeNormal {
		t.Errorf("mode = %v, want modeNormal (no confirm modal for an unclean work stream)", m.mode)
	}
	if m.archiveTarget != "" {
		t.Errorf("archiveTarget = %q, want empty", m.archiveTarget)
	}
	if !strings.Contains(m.statusMsg, "cleaned up") || !strings.Contains(m.statusMsg, ":cleanup") {
		t.Errorf("statusMsg = %q, want a warning naming :cleanup", m.statusMsg)
	}
	if _, err := os.Stat(m.projSel); err != nil {
		t.Errorf("nothing should have moved: %v", err)
	}
	if _, err := os.Stat(root + ".backup"); !os.IsNotExist(err) {
		t.Errorf("backup root should not exist (err=%v)", err)
	}
	if len(wsp.branches) != 0 {
		t.Errorf("refused archive removed workspaces %v, want none", wsp.branches)
	}
}

// End-to-end through the modal: `y` on a cleaned-up work stream archives it and
// removes the wsp workspace for the project's branch.
func TestArchiveConfirmArchivesAndRemovesWorkspace(t *testing.T) {
	root := t.TempDir()
	wsp := &fakeWspRemover{}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.projectRoot = root
	m.wspRemover = wsp
	m.projSel = writeProject(t, root, "beta", "beta-branch", true)
	m = focusProjectsPane(t, m)

	m, _ = runProjectCommand(t, m, "archive")
	if m.mode != modeConfirmArchive {
		t.Fatalf("mode = %v, want modeConfirmArchive", m.mode)
	}
	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = step.(model)

	if m.mode != modeNormal {
		t.Errorf("after y, mode = %v, want modeNormal", m.mode)
	}
	if !strings.Contains(m.statusMsg, "archived beta") {
		t.Errorf("statusMsg = %q, want an archived confirmation", m.statusMsg)
	}
	if _, err := os.Stat(filepath.Join(root, "beta")); !os.IsNotExist(err) {
		t.Errorf("project dir still in the workspace root (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(archivedDir(t, root, "beta"), "project.yaml")); err != nil {
		t.Errorf("archived project missing: %v", err)
	}
	if len(wsp.branches) != 1 || wsp.branches[0] != "beta-branch" {
		t.Errorf("wsp removals = %v, want [beta-branch]", wsp.branches)
	}
}

// gitArchive runs git in dir with a fixed identity, signing off.
func gitArchive(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// :archive deletes the project's task worktrees and its refs/heads/wm/<pb>/*
// and refs/wm/<pb>/* in every repo before wsp is asked to remove the
// workspace (docs/parallel-task-worktrees.md X6), so they are gone even when
// `wsp rm` would leave the repo's refs behind (a worktree of a shared mirror).
// Another project's wm/ refs stay.
func TestArchiveRemovesTaskWorktreesAndRefsBeforeWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	wsRoot := t.TempDir()
	const branch = "beta-branch"
	ws := writeWorkspace(t, wsRoot, branch)
	repo := filepath.Join(ws, "widget")
	gitArchive(t, repo, "init", "-q", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitArchive(t, repo, "add", "-A")
	gitArchive(t, repo, "commit", "-q", "-m", "init")
	// A failed task's worktree with unintegrated work, a branch without a
	// worktree, a refs/wm/ ref, and another project's branch.
	wt := filepath.Join(ws, ".worktrees", "stuck", "widget")
	gitArchive(t, repo, "worktree", "add", "-q", "-b", "wm/"+branch+"/stuck", wt)
	if err := os.WriteFile(filepath.Join(wt, "wip"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitArchive(t, wt, "add", "-A")
	gitArchive(t, wt, "commit", "-q", "-m", "unintegrated")
	gitArchive(t, repo, "branch", "wm/"+branch+"/loose")
	gitArchive(t, repo, "update-ref", "refs/wm/"+branch+"/attempt", "HEAD")
	gitArchive(t, repo, "branch", "wm/other/keep")

	wsp := &fakeWspRemover{root: wsRoot}
	var atRemove string
	wsp.removeHook = func(string) {
		atRemove = gitArchive(t, repo, "for-each-ref", "--format=%(refname)", "refs/heads/wm/", "refs/wm/")
		if _, err := os.Stat(filepath.Join(ws, ".worktrees")); !os.IsNotExist(err) {
			t.Errorf(".worktrees/ still there when wsp rm runs (err=%v)", err)
		}
	}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.projectRoot = root
	m.wspRemover = wsp
	m.projSel = writeProject(t, root, "beta", branch, true)
	m = focusProjectsPane(t, m)
	m, _ = runProjectCommand(t, m, "archive")
	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = step.(model)

	if !strings.Contains(m.statusMsg, "archived beta") {
		t.Fatalf("statusMsg = %q, want an archived confirmation", m.statusMsg)
	}
	if len(wsp.branches) != 1 {
		t.Fatalf("wsp removals = %v, want one", wsp.branches)
	}
	if atRemove != "refs/heads/wm/other/keep" {
		t.Errorf("wm refs when wsp rm ran = %q, want only the other project's", atRemove)
	}
	if got := gitArchive(t, repo, "worktree", "list", "--porcelain"); strings.Contains(got, ".worktrees") {
		t.Errorf("task worktree still registered:\n%s", got)
	}
}

// archivedDir returns the single timestamp-suffixed archive of name under
// root's backup root, failing the test if there is not exactly one.
func archivedDir(t *testing.T, root, name string) string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(root+".backup", name+"-*"))
	if err != nil || len(m) != 1 {
		t.Fatalf("archives of %s = %v (err=%v), want exactly one", name, m, err)
	}
	return m[0]
}

// The status line names the real, timestamp-suffixed destination.
func TestArchiveConfirmStatusUsesSuffixedName(t *testing.T) {
	t.Cleanup(control.SetClock(func() time.Time {
		return time.Date(2026, 12, 2, 11, 3, 30, 0, time.FixedZone("PST", -8*3600))
	}))
	root := t.TempDir()
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.projectRoot = root
	m.wspRemover = &fakeWspRemover{}
	m.projSel = writeProject(t, root, "temp", "temp-branch", true)
	m = focusProjectsPane(t, m)

	m, _ = runProjectCommand(t, m, "archive")
	if view := m.renderConfirmArchiveModal(); !strings.Contains(view, "temp-20261202-190330") {
		t.Errorf("confirm modal does not preview the suffixed name:\n%s", view)
	}
	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = step.(model)

	want := "archived temp to " + filepath.Join(root+".backup", "temp-20261202-190330")
	if m.statusMsg != want {
		t.Errorf("statusMsg = %q, want %q", m.statusMsg, want)
	}
}

// Archiving the same name twice succeeds and keeps both archives apart.
func TestArchiveProjectSameNameTwice(t *testing.T) {
	clock := time.Date(2026, 12, 2, 19, 3, 30, 0, time.UTC)
	t.Cleanup(control.SetClock(func() time.Time { return clock }))
	root := t.TempDir()

	p1 := writeProject(t, root, "again", "again", true)
	if err := os.WriteFile(filepath.Join(filepath.Dir(p1), "marker"), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := archiveProject(root, p1, &fakeWspRemover{})
	if err != nil {
		t.Fatalf("first archive: %v", err)
	}
	// Same second: collision suffix keeps them distinct.
	p2 := writeProject(t, root, "again", "again", true)
	second, err := archiveProject(root, p2, &fakeWspRemover{})
	if err != nil {
		t.Fatalf("second archive: %v", err)
	}
	if first == second {
		t.Fatalf("both archives landed in %s", first)
	}
	if filepath.Base(first) != "again-20261202-190330" || filepath.Base(second) != "again-20261202-190330-2" {
		t.Errorf("archives = %s, %s", filepath.Base(first), filepath.Base(second))
	}
	if b, err := os.ReadFile(filepath.Join(first, "marker")); err != nil || string(b) != "first" {
		t.Errorf("first archive contents disturbed: %q, %v", b, err)
	}
}
