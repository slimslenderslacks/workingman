package task

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadExampleNoDeps(t *testing.T) {
	tk, err := Load("../../examples/tasks/01-add-healthz-handler.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if tk.Name != "add-healthz-handler" {
		t.Errorf("Name = %q", tk.Name)
	}
	if tk.Status != StatusReady {
		t.Errorf("Status = %q, want ready", tk.Status)
	}
	if len(tk.DependsOn) != 0 {
		t.Errorf("DependsOn = %v, want empty", tk.DependsOn)
	}
	if tk.Attempts != 0 {
		t.Errorf("Attempts = %d, want 0", tk.Attempts)
	}
}

// TestSourceRoundTrip pins the review agent's correlation field: a task tagged
// with the PR signal it addresses must save and load intact (so a later poll can
// dedup against it), and Source must stay out of the YAML for ordinary tasks.
func TestSourceRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "fix-comment.yaml")
	if err := Save(dst, &Task{
		Name:   "fix-comment",
		Status: StatusReady,
		Source: &Source{Kind: "pr-comment", Ref: "PRRT_kwDOabc", PR: 42},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Source == nil {
		t.Fatalf("Source = nil, want the pr-comment correlation")
	}
	if got.Source.Kind != "pr-comment" || got.Source.Ref != "PRRT_kwDOabc" || got.Source.PR != 42 {
		t.Errorf("Source = %+v, want {pr-comment, PRRT_kwDOabc, 42}", got.Source)
	}

	bare := filepath.Join(t.TempDir(), "plain.yaml")
	if err := Save(bare, &Task{Name: "plain", Status: StatusReady}); err != nil {
		t.Fatalf("Save bare: %v", err)
	}
	data, err := os.ReadFile(bare)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), "source:") {
		t.Errorf("source leaked into a plain task's YAML:\n%s", data)
	}
}

func TestIsPushTask(t *testing.T) {
	cases := []struct {
		name string
		src  *Source
		want bool
	}{
		{"no source", nil, false},
		{"comment fix", &Source{Kind: "pr-comment", Ref: "PRRT_x", PR: 1}, false},
		{"check fix", &Source{Kind: "pr-check", Ref: "build", PR: 1}, false},
		{"push task", &Source{Kind: SourceKindPush, PR: 1}, true},
	}
	for _, tc := range cases {
		tk := &Task{Name: "t", Source: tc.src}
		if got := tk.IsPushTask(); got != tc.want {
			t.Errorf("%s: IsPushTask() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLoadExampleWithDeps(t *testing.T) {
	tk, err := Load("../../examples/tasks/02-add-readiness-probe.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(tk.DependsOn) != 1 || tk.DependsOn[0] != "add-healthz-handler" {
		t.Errorf("DependsOn = %v, want [add-healthz-handler]", tk.DependsOn)
	}
}

func TestRoundTrip(t *testing.T) {
	src, err := Load("../../examples/tasks/02-add-readiness-probe.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "t.yaml")
	if err := Save(dst, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	// Path is set from the load path and intentionally not persisted, so
	// compare the rest of the struct after normalising it.
	srcCopy := *src
	srcCopy.Path = reloaded.Path
	if !reflect.DeepEqual(&srcCopy, reloaded) {
		t.Errorf("round-trip mismatch:\n src=%+v\n got=%+v", srcCopy, reloaded)
	}
	if reloaded.Path != dst {
		t.Errorf("Path = %q, want %q", reloaded.Path, dst)
	}
}

func TestCommitArtifactsRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "t.yaml")
	src := &Task{
		Name:        "x",
		Description: "do the thing",
		Status:      StatusCommitted,
		Summary:     "Renamed gwctl to cp and updated all callers.",
		Commits: []Commit{
			{Repo: "mcpruntime", Hash: "abc123"},
			{Repo: "sandboxes", Hash: "def456"},
		},
		CreatedFiles: []string{"/tmp/notes.md"},
	}
	if err := Save(dst, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Summary != src.Summary {
		t.Errorf("Summary = %q, want %q", got.Summary, src.Summary)
	}
	if !reflect.DeepEqual(got.Commits, src.Commits) {
		t.Errorf("Commits = %+v, want %+v", got.Commits, src.Commits)
	}
	if !reflect.DeepEqual(got.CreatedFiles, src.CreatedFiles) {
		t.Errorf("CreatedFiles = %+v, want %+v", got.CreatedFiles, src.CreatedFiles)
	}
}

func TestCommitArtifactsOmittedWhenEmpty(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "t.yaml")
	if err := Save(dst, &Task{Name: "x", Status: StatusReady}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, key := range []string{"summary:", "commits:", "created_files:"} {
		if strings.Contains(string(data), key) {
			t.Errorf("empty task yaml should not contain %q; got:\n%s", key, string(data))
		}
	}
}

func TestCompletedAtRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "t.yaml")
	when := time.Date(2026, 6, 21, 18, 49, 0, 0, time.UTC)
	if err := Save(dst, &Task{Name: "x", Status: StatusCommitted, CompletedAt: &when}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.CompletedAt == nil || !got.CompletedAt.Equal(when) {
		t.Errorf("CompletedAt = %v, want %v", got.CompletedAt, when)
	}

	// A task that never completed must omit the field entirely.
	dst2 := filepath.Join(t.TempDir(), "t2.yaml")
	if err := Save(dst2, &Task{Name: "y", Status: StatusReady}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(dst2)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(data), "completed_at") {
		t.Errorf("nil CompletedAt should be omitted from yaml; got:\n%s", string(data))
	}
}

func TestLoadBackfillsModelDefault(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "nomodel.yaml")
	if err := writeRaw(dst, "name: x\nstatus: ready\n"); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	tk, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if tk.Model != ModelDefault {
		t.Errorf("Model = %q, want %q (backfill when field is absent)", tk.Model, ModelDefault)
	}
}

func TestLoadPreservesExplicitModel(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "withmodel.yaml")
	if err := writeRaw(dst, "name: x\nstatus: ready\nmodel: haiku\n"); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	tk, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if tk.Model != "haiku" {
		t.Errorf("Model = %q, want %q (explicit value must survive Load)", tk.Model, "haiku")
	}
}

func TestValidName(t *testing.T) {
	valid := []string{"a", "add-healthz-handler", "task2", "00-mystery-task", strings.Repeat("a", MaxNameLen)}
	for _, name := range valid {
		if !ValidName(name) {
			t.Errorf("ValidName(%q) = false, want true", name)
		}
	}
	invalid := []string{
		"",                                // blank
		"Add Healthz Handler",             // spaces, uppercase
		"add_healthz_handler",             // underscores
		"-leading-hyphen",                 // leading hyphen
		"trailing-hyphen-",                // trailing hyphen
		"double--hyphen",                  // doubled hyphen
		strings.Repeat("a", MaxNameLen+1), // over length
	}
	for _, name := range invalid {
		if ValidName(name) {
			t.Errorf("ValidName(%q) = true, want false", name)
		}
	}
}

func TestSlugify(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Add Healthz Handler!", "add-healthz-handler"},
		{"add_healthz_handler", "add-healthz-handler"},
		{"  leading and trailing  ", "leading-and-trailing"},
		{"", "task"},
		{"!!!", "task"},
		{strings.Repeat("a", MaxNameLen+10), strings.Repeat("a", MaxNameLen)},
	}
	for _, c := range cases {
		if got := Slugify(c.in); got != c.want {
			t.Errorf("Slugify(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Every non-empty input must slugify to something ValidName accepts.
	for _, c := range cases {
		if got := Slugify(c.in); !ValidName(got) {
			t.Errorf("Slugify(%q) = %q, which ValidName rejects", c.in, got)
		}
	}
}

// Save is the single choke point for writing a task file, so an over-length
// name must never reach disk. Save asserts the invariant (refuses with an error
// and writes nothing) rather than silently truncating, since truncating in
// isolation would break other tasks' depends_on. Repair-with-context is
// taskgraph.Load's job. An empty Name (the seed signal) and a valid name are
// both accepted.
func TestSaveRefusesOverlongName(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "long.yaml")
	src := &Task{Name: strings.Repeat("a", MaxNameLen+20), Status: StatusReady}
	if err := Save(dst, src); err == nil {
		t.Fatalf("Save accepted an over-length name")
	}
	// Nothing must have been written.
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("Save wrote a file for a refused name: stat err = %v", err)
	}

	// An empty seed name is allowed (planning fills it in later).
	seed := filepath.Join(t.TempDir(), "seed.yaml")
	if err := Save(seed, &Task{Status: StatusReady}); err != nil {
		t.Fatalf("Save rejected an empty seed name: %v", err)
	}

	// An already-valid name is written verbatim.
	dst2 := filepath.Join(t.TempDir(), "ok.yaml")
	if err := Save(dst2, &Task{Name: "add-healthz-handler", Status: StatusReady}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	ok, err := Load(dst2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if ok.Name != "add-healthz-handler" {
		t.Errorf("Save mangled valid name: got %q", ok.Name)
	}
}

func TestInvalidStatusRejected(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "bad.yaml")
	if err := writeRaw(dst, "name: x\nstatus: notathing\n"); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	if _, err := Load(dst); err == nil {
		t.Errorf("Load accepted invalid status")
	}
}

// A requested `model: default` stays the requested value; the concrete model
// the agent ran under lives in resolved_model and wins for display. Likewise
// for harness. Both resolved fields are omitted until set.
func TestResolvedModelAndHarnessRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "x.yaml")
	if err := writeRaw(dst, "name: x\nstatus: ready\nmodel: default\n"); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	tk, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := tk.DisplayModel(); got != ModelDefault {
		t.Errorf("DisplayModel before run = %q, want %q", got, ModelDefault)
	}
	if got := tk.DisplayHarness(); got != HarnessDefault {
		t.Errorf("DisplayHarness before run = %q, want %q", got, HarnessDefault)
	}
	if err := Save(dst, tk); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, _ := os.ReadFile(dst)
	for _, k := range []string{"resolved_model", "resolved_harness", "harness:"} {
		if strings.Contains(string(data), k) {
			t.Errorf("unset %s should be omitted; got:\n%s", k, data)
		}
	}

	if err := Update(dst, func(t *Task) bool {
		t.ResolvedModel = "claude-opus-5-5"
		t.ResolvedHarness = "slimslenderslacks/claude-code-acp:0.90.0"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := Load(dst)
	if err != nil {
		t.Fatalf("Load after Update: %v", err)
	}
	if got.Model != ModelDefault {
		t.Errorf("Model = %q, want the requested %q kept", got.Model, ModelDefault)
	}
	if got.DisplayModel() != "claude-opus-5-5" {
		t.Errorf("DisplayModel = %q, want claude-opus-5-5", got.DisplayModel())
	}
	if got.DisplayHarness() != "slimslenderslacks/claude-code-acp:0.90.0" {
		t.Errorf("DisplayHarness = %q, want the template", got.DisplayHarness())
	}
}

// Update only writes when fn reports a change.
func TestUpdateSkipsUnchanged(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "x.yaml")
	raw := "name: x\nstatus: ready\n"
	if err := writeRaw(dst, raw); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	if err := Update(dst, func(*Task) bool { return false }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	data, _ := os.ReadFile(dst)
	if string(data) != raw {
		t.Errorf("file rewritten on a no-op Update:\n%s", data)
	}
}

// UpdateIf's check sees the bytes under the lock and stops the write.
func TestUpdateIfCheck(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "x.yaml")
	raw := "name: x\nstatus: failed\n"
	if err := writeRaw(dst, raw); err != nil {
		t.Fatalf("writeRaw: %v", err)
	}
	refused := errors.New("stale")
	ran := false
	err := UpdateIf(dst, func(data []byte) error {
		if string(data) != raw {
			t.Errorf("check saw %q", data)
		}
		return refused
	}, func(*Task) bool { ran = true; return true })
	if err != refused || ran {
		t.Errorf("err = %v, fn ran = %v", err, ran)
	}
	if err := UpdateIf(dst, func([]byte) error { return nil }, func(tk *Task) bool { tk.Status = StatusReady; return true }); err != nil {
		t.Fatal(err)
	}
	if tk, _ := Load(dst); tk.Status != StatusReady {
		t.Errorf("status = %q", tk.Status)
	}
}

func TestEffectiveHarness(t *testing.T) {
	for _, tc := range []struct{ task, project, want string }{
		{"", "", ""},
		{"", "claude-acp-java", "claude-acp-java"},
		{"codex-acp", "claude-acp-java", "codex-acp"},
		{" ", " claude-acp-java ", "claude-acp-java"},
	} {
		if got := (&Task{Harness: tc.task}).EffectiveHarness(tc.project); got != tc.want {
			t.Errorf("EffectiveHarness(task %q, project %q) = %q, want %q", tc.task, tc.project, got, tc.want)
		}
	}
	if got := PickHarness("", "", "kind-h"); got != "kind-h" {
		t.Errorf("PickHarness = %q, want the first non-blank", got)
	}
}
