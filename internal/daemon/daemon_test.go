package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// safeBuf is a thread-safe buffer for tests that race the daemon goroutine.
type safeBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *safeBuf) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

// waitFor polls the buffer until want appears or 2s elapses. Returns the
// snapshot at the moment we either saw it or gave up, for use in error messages.
func waitFor(t *testing.T, buf *safeBuf, want string) (bool, string) {
	t.Helper()
	return waitForWithin(t, buf, want, 2*time.Second)
}

func waitForWithin(t *testing.T, buf *safeBuf, want string, dur time.Duration) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		s := buf.String()
		if strings.Contains(s, want) {
			return true, s
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false, buf.String()
}

// waitForCount waits until want appears at least n times in buf, or dur
// elapses. Used to step through orchestrated lifecycles where the same
// audit event (e.g. session_started) fires once per dispatched agent.
func waitForCount(t *testing.T, buf *safeBuf, want string, n int, dur time.Duration) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		s := buf.String()
		if strings.Count(s, want) >= n {
			return true, s
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false, buf.String()
}

func startDaemon(t *testing.T, root string) (*safeBuf, context.CancelFunc) {
	t.Helper()
	buf := &safeBuf{}
	a := audit.New(buf)
	d, err := newDaemon(t, []string{root}, a)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = d.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	// Give fsnotify a beat to install watches before the test writes files.
	if ok, snap := waitFor(t, buf, "watch_root"); !ok {
		t.Fatalf("daemon never logged watch_root: %q", snap)
	}
	return buf, cancel
}

func TestProjectAgentWriteIsObserved(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	path := filepath.Join(root, "project.yaml")
	p := &project.Project{
		Description: "test",
		Branch:      "feat/x",
		Status:      project.StatusReady,
	}
	if err := project.SaveAs(path, p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}

	ok, snap := waitFor(t, buf, "project_updated")
	if !ok {
		t.Fatalf("no project_updated event seen.\naudit:\n%s", snap)
	}
	if !strings.Contains(snap, "status=ready") {
		t.Errorf("expected status=ready in audit, got: %s", snap)
	}
	if !strings.Contains(snap, "writer=agent") {
		t.Errorf("expected writer=agent in audit, got: %s", snap)
	}
}

func TestDaemonWriteIsIgnored(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	path := filepath.Join(root, "project.yaml")
	p := &project.Project{Branch: "x", Status: project.StatusReady}
	if err := project.Save(path, p); err != nil { // forces UpdatedBy=daemon
		t.Fatalf("Save: %v", err)
	}

	// Give fsnotify time to deliver — we expect *no* project_updated entry.
	time.Sleep(250 * time.Millisecond)
	if strings.Contains(buf.String(), "project_updated") {
		t.Errorf("daemon-written file should have been ignored.\naudit:\n%s", buf.String())
	}
}

func TestEmptyFileLogged(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	path := filepath.Join(root, "project.yaml")
	if err := writeFile(path, nil); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_unpopulated"); !ok {
		t.Fatalf("no project_unpopulated event seen.\naudit:\n%s", snap)
	}
}

// TestSeedFileRoutesToProjectAgent covers the project.md-derived seed: a
// project.yaml that already carries a description but no status yet. It is
// not Empty() (the description is set), so it must be caught by the broader
// Unpopulated() check and routed to the project agent just like a blank file.
func TestSeedFileRoutesToProjectAgent(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	path := filepath.Join(root, "project.yaml")
	seed := &project.Project{Description: "build a widget in acme/widgets on branch feat/widget"}
	if err := project.SaveAs(path, seed, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs seed: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_unpopulated"); !ok {
		t.Fatalf("description seed not routed as unpopulated.\naudit:\n%s", snap)
	}
}

func TestNewDirectoryIsPickedUp(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	// Create the new subtree first and wait until the daemon has actually
	// installed a watch on it. Writing the file before the kqueue watch is
	// registered races on macOS — the file change isn't delivered.
	sub := filepath.Join(root, "later")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if ok, snap := waitFor(t, buf, "watch_added"); !ok {
		t.Fatalf("daemon never watched new dir.\naudit:\n%s", snap)
	}

	path := filepath.Join(sub, "project.yaml")
	p := &project.Project{Branch: "x", Status: project.StatusReady}
	if err := project.SaveAs(path, p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_updated"); !ok {
		t.Fatalf("daemon did not pick up file in new dir.\naudit:\n%s", snap)
	}
}

func TestDaemonStampsCreatedAtOnFirstObservation(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	path := filepath.Join(root, "project.yaml")
	p := &project.Project{
		Description: "x", Branch: "feat/y", Status: project.StatusReady,
	}
	if err := project.SaveAs(path, p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_created_stamped"); !ok {
		t.Fatalf("daemon never stamped created_at.\naudit:\n%s", snap)
	}

	reloaded, err := project.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.CreatedAt == nil {
		t.Fatal("CreatedAt still nil after daemon stamp")
	}
	if time.Since(*reloaded.CreatedAt) > 2*time.Second {
		t.Errorf("CreatedAt too far in the past: %v", reloaded.CreatedAt)
	}
}

// TestNewDirWithFileIsPickedUp exercises mkdir + write an empty
// project.yaml back-to-back. The directory watch is installed after the
// file already exists on disk, so without the post-watch scan the file's
// Create event is missed and the project agent never fires.
func TestNewDirWithFileIsPickedUp(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "newproj")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(sub, "project.yaml")
	if err := writeFile(path, nil); err != nil {
		t.Fatalf("writeFile: %v", err)
	}

	if ok, snap := waitFor(t, buf, "project_unpopulated"); !ok {
		t.Fatalf("daemon did not observe empty project.yaml in new dir.\naudit:\n%s", snap)
	}
}

// TestProjectSeedFileCreatesUnpopulatedYAML is the primary project.md
// bootstrap path: dropping project.md into an already-watched project
// directory writes a description-only project.yaml, which the daemon then
// routes as unpopulated (see handleProjectSeed and dispatchProject's
// Unpopulated handling) just as the old `:new` seed did.
func TestProjectSeedFileCreatesUnpopulatedYAML(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "widget")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if ok, snap := waitFor(t, buf, "watch_added"); !ok {
		t.Fatalf("daemon never watched new dir.\naudit:\n%s", snap)
	}

	mdPath := filepath.Join(sub, "project.md")
	if err := writeFile(mdPath, []byte("build a widget in acme/widgets on branch feat/widget\n")); err != nil {
		t.Fatalf("writeFile: %v", err)
	}

	if ok, snap := waitFor(t, buf, "project_seed_created"); !ok {
		t.Fatalf("daemon never created a seed from project.md.\naudit:\n%s", snap)
	}
	if ok, snap := waitFor(t, buf, "project_unpopulated"); !ok {
		t.Fatalf("seed project.yaml not routed as unpopulated.\naudit:\n%s", snap)
	}

	p, err := project.Load(filepath.Join(sub, "project.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.Description != "build a widget in acme/widgets on branch feat/widget" {
		t.Errorf("description = %q, want the trimmed project.md content", p.Description)
	}
	if !p.Unpopulated() {
		t.Errorf("seed status = %q, want unpopulated (empty)", p.Status)
	}
}

// TestProjectSeedFileInNewDirIsPickedUp mirrors TestNewDirWithFileIsPickedUp
// for the project.md trigger: mkdir + write project.md back-to-back, so the
// directory's own watch is installed after project.md already exists on
// disk. Without maybeWatchNewDir's post-watch scan the file's Create event
// would be missed and the project would never get bootstrapped.
func TestProjectSeedFileInNewDirIsPickedUp(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "gadget")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := writeFile(filepath.Join(sub, "project.md"), []byte("build a gadget\n")); err != nil {
		t.Fatalf("writeFile: %v", err)
	}

	if ok, snap := waitFor(t, buf, "project_seed_created"); !ok {
		t.Fatalf("daemon did not bootstrap project.md in new dir.\naudit:\n%s", snap)
	}
}

// TestProjectSeedIgnoredOnceYAMLExists guards the one-time-bootstrap
// contract: once project.yaml exists, project.md is historical scaffolding
// — further writes to it (or its initial arrival after a manually-created
// project.yaml) must not touch the project file.
func TestProjectSeedIgnoredOnceYAMLExists(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "widget")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	yamlPath := filepath.Join(sub, "project.yaml")
	existing := &project.Project{
		Description: "already bootstrapped", Branch: "feat/widget", Status: project.StatusWorking,
	}
	if err := project.SaveAs(yamlPath, existing, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_updated"); !ok {
		t.Fatalf("daemon never observed the pre-existing project.\naudit:\n%s", snap)
	}

	if err := writeFile(filepath.Join(sub, "project.md"), []byte("a stray project.md\n")); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	// Give fsnotify time to deliver — we expect no seed write.
	time.Sleep(250 * time.Millisecond)
	if strings.Contains(buf.String(), "project_seed_created") {
		t.Errorf("project.md should be ignored once project.yaml exists.\naudit:\n%s", buf.String())
	}

	reloaded, err := project.Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.Description != "already bootstrapped" {
		t.Errorf("description = %q, want it untouched by the stray project.md", reloaded.Description)
	}
}

// TestProjectSeedEmptyFileIgnored guards against an empty project.md
// producing a description-less seed that would otherwise loop the project
// agent forever with nothing to work from.
func TestProjectSeedEmptyFileIgnored(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "empty")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := writeFile(filepath.Join(sub, "project.md"), []byte("   \n")); err != nil {
		t.Fatalf("writeFile: %v", err)
	}

	if ok, snap := waitFor(t, buf, "project_seed_empty"); !ok {
		t.Fatalf("blank project.md should be logged and skipped.\naudit:\n%s", snap)
	}
	if _, err := project.Load(filepath.Join(sub, "project.yaml")); err == nil {
		t.Errorf("project.yaml should not have been created from a blank project.md")
	}
}

func TestWorkspaceReposForCombinesAndFlags(t *testing.T) {
	p := &project.Project{
		Repos:    []project.Repo{{Org: "docker", Name: "desktop"}},
		NewRepos: []project.Repo{{Org: "slimslenderslacks", Name: "weather-tui-madness", Visibility: "public"}},
	}
	got := workspaceReposFor(p)
	if len(got) != 2 {
		t.Fatalf("want 2 repos, got %d: %+v", len(got), got)
	}
	// Existing repo: cloned as-is, not flagged for creation.
	if got[0].Identity != "github.com/docker/desktop" || got[0].Create {
		t.Errorf("existing repo = %+v, want github.com/docker/desktop Create=false", got[0])
	}
	// New repo: flagged Create with visibility carried through.
	if got[1].Identity != "github.com/slimslenderslacks/weather-tui-madness" ||
		!got[1].Create || got[1].Visibility != "public" {
		t.Errorf("new repo = %+v, want Create=true visibility=public", got[1])
	}
}

// newDaemon is New for tests: it closes the daemon's inotify watcher on
// cleanup. Many tests build a Daemon without ever calling Run (whose shutdown
// closes it), and each leaked watcher holds one of the per-user inotify
// instances (fs.inotify.max_user_instances, often 128) — leak enough and New
// fails with "too many open files". Close is idempotent, and this cleanup is
// registered before any the test adds, so it runs after Run has returned.
func newDaemon(t *testing.T, roots []string, a *audit.Logger, opts ...Option) (*Daemon, error) {
	t.Helper()
	d, err := New(roots, a, opts...)
	if d != nil {
		// Problem notifications must never reach the real post-office store.
		if d.problemSink == nil {
			d.problemSink = discardSink{}
		}
		// Nor may session prompt delivery read it.
		if d.sessionPrompts.dir == "" {
			d.sessionPrompts.dir = t.TempDir()
		}
		// Liveness probes (reconciled sessions' Wait loops, the API) must never
		// run the host's sbx or write its lock under a test's TempDir: an adopted
		// session probes from a goroutine that outlives the test. A test's fake
		// sbx (runner.SbxPath) still answers; without one the probe is
		// inconclusive, as when sbx is missing.
		if d.sbxList == nil {
			d.sbxList = &sbx.ListCache{Client: sbx.Client{Attempts: 1, Run: func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if d.runner == nil || d.runner.SbxPath == "" {
					return nil, nil, errors.New("sbx not available in tests")
				}
				return sbx.ExecOutput(ctx, d.runner.SbxPath, args...)
			}}}
		}
		t.Cleanup(func() { _ = d.watcher.Close() })
	}
	return d, err
}

// TestProjectGetsIntakeDir: a newly seeded project gets an empty intake/
// directory, and an existing one (with its files) is left untouched.
func TestProjectGetsIntakeDir(t *testing.T) {
	root := t.TempDir()
	buf, _ := startDaemon(t, root)

	sub := filepath.Join(root, "widget")
	if err := mkdirAll(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if ok, snap := waitFor(t, buf, "watch_added"); !ok {
		t.Fatalf("daemon never watched new dir.\naudit:\n%s", snap)
	}
	if err := writeFile(filepath.Join(sub, "project.md"), []byte("build a widget\n")); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	if ok, snap := waitFor(t, buf, "project_unpopulated"); !ok {
		t.Fatalf("seed not routed.\naudit:\n%s", snap)
	}
	fi, err := os.Stat(filepath.Join(sub, "intake"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("intake/ not created: %v", err)
	}
}
