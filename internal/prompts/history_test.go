package prompts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// historyStore is a store over files above the embedded layer that records
// into a fresh history.
func historyStore(t *testing.T, files map[string]string) (*Store, *History, string) {
	t.Helper()
	dir := t.TempDir()
	WriteTestFiles(t, dir, files)
	h := NewHistory(filepath.Join(t.TempDir(), "prompt-history"))
	s, err := NewStoreWithOptions(Options{Logf: t.Logf, History: h}, DirLayer(dir), EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	return s, h, dir
}

// A render stores its version once; read back, it has every reachable
// template's text and source and hashes to the version.
func TestHistoryStoresRenderAndReadsBack(t *testing.T) {
	s, h, dir := historyStore(t, map[string]string{
		"task.tmpl":                 `task {{.TaskName}} {{template "house"}}` + "\n",
		"partials/house-style.tmpl": `{{define "house"}}style{{end}}`,
	})
	r := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"})
	versions, err := ListHistory(h.Root())
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0] != r.TemplateVersion {
		t.Fatalf("stored versions = %v, want [%s]", versions, r.TemplateVersion)
	}
	for _, v := range []string{r.TemplateVersion, r.ShortVersion()} {
		e, err := ReadHistory(h.Root(), v)
		if err != nil {
			t.Fatalf("ReadHistory(%s): %v", v, err)
		}
		if e.Version != r.TemplateVersion || e.Kind != "task" || e.StoredAt.IsZero() {
			t.Errorf("entry = %+v", e)
		}
		if len(e.Files) != len(r.Sources) {
			t.Fatalf("files = %d, want %d (%v)", len(e.Files), len(r.Sources), r.Sources)
		}
		for i, f := range e.Files {
			if f.Template != r.Sources[i].Template || f.Source != r.Sources[i].Source {
				t.Errorf("file %d = %s from %s, want %+v", i, f.Template, f.Source, r.Sources[i])
			}
		}
		if got, ok := e.Text("task.tmpl"); !ok || string(got) != `task {{.TaskName}} {{template "house"}}`+"\n" {
			t.Errorf("task.tmpl = %q", got)
		}
		if got, ok := e.Text("partials/house-style.tmpl"); !ok || string(got) != `{{define "house"}}style{{end}}` {
			t.Errorf("partial = %q", got)
		}
		if !strings.HasPrefix(e.Files[0].Source, dir) && !strings.HasPrefix(e.Files[1].Source, dir) {
			t.Errorf("no file records the dir layer as its source: %+v", e.Files)
		}
	}
}

// The same version is stored once however often it renders, and the stored
// files are never rewritten; a new version gets its own entry.
func TestHistorySameVersionStoredOnce(t *testing.T) {
	s, h, dir := historyStore(t, map[string]string{"task.tmpl": "one {{.TaskName}}\n"})
	first := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"})
	manifest := filepath.Join(h.Root(), first.TemplateVersion, HistoryManifest)
	fi, err := os.Stat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if r := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"}); r.TemplateVersion != first.TemplateVersion {
			t.Fatalf("version moved without an edit")
		}
	}
	// A fresh History over the same root (a daemon restart) finds it stored.
	again, err := NewHistory(h.Root()).Record(first)
	if err != nil || again {
		t.Errorf("Record on a restarted history = %v, %v; want not stored again", again, err)
	}
	if fi2, err := os.Stat(manifest); err != nil || !fi2.ModTime().Equal(fi.ModTime()) {
		t.Errorf("manifest rewritten: %v", err)
	}

	future := time.Now().Add(time.Hour)
	WriteTestFiles(t, dir, map[string]string{"task.tmpl": "two {{.TaskName}}\n"})
	if err := os.Chtimes(filepath.Join(dir, "task.tmpl"), future, future); err != nil {
		t.Fatal(err)
	}
	second := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"})
	if second.TemplateVersion == first.TemplateVersion {
		t.Fatal("edit did not move the version")
	}
	versions, err := ListHistory(h.Root())
	if err != nil || len(versions) != 2 {
		t.Fatalf("stored versions = %v, %v; want 2", versions, err)
	}
	e, err := ReadHistory(h.Root(), first.ShortVersion())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := e.Text("task.tmpl"); string(got) != "one {{.TaskName}}\n" {
		t.Errorf("old version's text = %q after the edit, want the original", got)
	}
	des, err := os.ReadDir(h.Root())
	if err != nil {
		t.Fatal(err)
	}
	if len(des) != 2 {
		t.Errorf("history root holds %d entries, want 2 (no temp dirs left)", len(des))
	}
}

// Record is idempotent: recording a version again reports it stored already.
func TestHistoryRecordIdempotent(t *testing.T) {
	s, h, _ := historyStore(t, map[string]string{"task.tmpl": "t {{.TaskName}}\n"})
	r := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"}) // stores it
	for range 2 {
		stored, err := h.Record(r)
		if err != nil || stored {
			t.Errorf("Record = %v, %v; want already stored", stored, err)
		}
	}
	// A version left by another writer counts as stored.
	other := NewHistory(filepath.Join(t.TempDir(), "h"))
	if stored, err := other.Record(r); err != nil || !stored {
		t.Fatalf("first Record = %v, %v", stored, err)
	}
	if stored, err := NewHistory(other.Root()).Record(r); err != nil || stored {
		t.Errorf("second writer's Record = %v, %v; want already stored", stored, err)
	}
}

// A Rendered not made by a store is not recorded.
func TestHistoryNotRecordedWithoutSources(t *testing.T) {
	h := NewHistory(filepath.Join(t.TempDir(), "h"))
	if stored, err := h.Record(Rendered{TemplateVersion: strings.Repeat("a", 64)}); err != nil || stored {
		t.Errorf("Record of a bare Rendered = %v, %v", stored, err)
	}
	if _, err := os.Stat(h.Root()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("history root created: %v", err)
	}
}

// The default store records nothing: only the daemon attaches a history.
func TestDefaultStoreHasNoHistory(t *testing.T) {
	if DefaultStore().history != nil {
		t.Error("the default store records history")
	}
}

func TestReadHistoryErrors(t *testing.T) {
	s, h, _ := historyStore(t, map[string]string{"task.tmpl": "t {{.TaskName}}\n"})
	r := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"})
	if _, err := ReadHistory(h.Root(), "0123456789ab"); !errors.Is(err, ErrHistoryNotFound) {
		t.Errorf("unknown version: %v, want ErrHistoryNotFound", err)
	}
	if _, err := ReadHistory(filepath.Join(t.TempDir(), "none"), r.ShortVersion()); !errors.Is(err, ErrHistoryNotFound) {
		t.Errorf("missing root: %v, want ErrHistoryNotFound", err)
	}
	if _, err := ReadHistory(h.Root(), "../etc"); err == nil {
		t.Error("bad version read")
	}
	// A tampered file fails its check.
	p := filepath.Join(h.Root(), r.TemplateVersion, historyFilesDir, "task.tmpl")
	if err := os.WriteFile(p, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadHistory(h.Root(), r.TemplateVersion); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Errorf("tampered file: %v, want a sha256 mismatch", err)
	}
}

// An ambiguous prefix is refused rather than picking one.
func TestReadHistoryAmbiguousPrefix(t *testing.T) {
	root := t.TempDir()
	for _, v := range []string{"ab" + strings.Repeat("0", 62), "ab" + strings.Repeat("1", 62)} {
		WriteTestFiles(t, filepath.Join(root, v), map[string]string{HistoryManifest: "{}"})
	}
	if _, err := ReadHistory(root, "ab"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("ambiguous prefix: %v", err)
	}
}

// Under go test a history outside the temp dir is refused.
func TestHistoryRefusesRealRootUnderTest(t *testing.T) {
	s, _ := NewTestStore(t, map[string]string{"task.tmpl": "t {{.TaskName}}\n"})
	r := mustRender(t, s, agent.TaskAgent, Data{TaskName: "x"})
	root, err := DefaultHistoryRoot()
	if err != nil {
		t.Skip(err)
	}
	if _, err := NewHistory(root).Record(r); err == nil || !strings.Contains(err.Error(), "outside the temp dir") {
		t.Errorf("Record under %s: %v, want refused", root, err)
	}
}

// An override of a template with an empty {{block}} hook leaves the hook's
// definition in the embedded file; the version still records one task.tmpl,
// the override, so the history can store it.
func TestHistoryRecordsOverrideOfTemplateWithBlockHook(t *testing.T) {
	task, err := fs.ReadFile(defaults.FS, "task.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	WriteTestFiles(t, dir, map[string]string{"task.tmpl": string(task) + "house rule\n"})
	root := t.TempDir()
	s, err := NewStoreWithOptions(Options{History: NewHistory(root), Logf: t.Logf}, DirLayer(dir), EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Render(agent.TaskAgent, Fixtures(agent.TaskAgent)[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, src := range r.Sources {
		if src.Template == "task.tmpl" {
			n++
			if !strings.HasPrefix(src.Source, dir) {
				t.Errorf("task.tmpl source = %s, want the override", src.Source)
			}
		}
	}
	if n != 1 {
		t.Errorf("sources = %+v, want task.tmpl once", r.Sources)
	}
	entry, err := ReadHistory(root, r.TemplateVersion)
	if err != nil {
		t.Fatalf("the version was not stored: %v", err)
	}
	if text, _ := entry.Text("task.tmpl"); !strings.HasSuffix(string(text), "house rule\n") {
		t.Errorf("stored task.tmpl is not the override")
	}
}
