package project

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestLoadExample(t *testing.T) {
	p, err := Load("../../examples/project.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.Branch != "feat/healthz-probe" {
		t.Errorf("Branch = %q, want feat/healthz-probe", p.Branch)
	}
	if p.Status != StatusReady {
		t.Errorf("Status = %q, want ready", p.Status)
	}
	if p.UpdatedBy != WriterAgent {
		t.Errorf("UpdatedBy = %q, want agent", p.UpdatedBy)
	}
	if len(p.Repos) != 2 || p.Repos[0].Name != "gateway" {
		t.Errorf("Repos = %+v, want [gateway, deploy-manifests]", p.Repos)
	}
	if p.Cron != "*/15 * * * *" {
		t.Errorf("Cron = %q", p.Cron)
	}
	// The example's schedule must carry a stop condition — a `cron:` without one
	// is a project the daemon refuses to schedule.
	if p.CronUnbounded() {
		t.Errorf("example cron has no stop condition: cron_until/cron_max_runs unset")
	}
	if p.CronMaxRuns != 96 {
		t.Errorf("CronMaxRuns = %d, want 96", p.CronMaxRuns)
	}
}

func TestSaveForcesDaemonWriter(t *testing.T) {
	src, err := Load("../../examples/project.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src.UpdatedBy != WriterAgent {
		t.Fatalf("precondition: example must be writer=agent, got %q", src.UpdatedBy)
	}
	dst := filepath.Join(t.TempDir(), "project.yaml")
	if err := Save(dst, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.UpdatedBy != WriterDaemon {
		t.Errorf("UpdatedBy after Save = %q, want daemon", reloaded.UpdatedBy)
	}
	// Save must not mutate the source struct.
	if src.UpdatedBy != WriterAgent {
		t.Errorf("Save mutated source UpdatedBy: %q", src.UpdatedBy)
	}
	reloaded.UpdatedBy = src.UpdatedBy
	if !reflect.DeepEqual(src, reloaded) {
		t.Errorf("round-trip mismatch:\n src=%+v\n got=%+v", src, reloaded)
	}
}

func TestSaveAsAgent(t *testing.T) {
	src, _ := Load("../../examples/project.yaml")
	dst := filepath.Join(t.TempDir(), "project.yaml")
	if err := SaveAs(dst, src, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	reloaded, _ := Load(dst)
	if reloaded.UpdatedBy != WriterAgent {
		t.Errorf("UpdatedBy = %q, want agent", reloaded.UpdatedBy)
	}
}

func TestCreatedAtRoundTripAndOmitEmpty(t *testing.T) {
	// Zero/missing CreatedAt must not produce a `created_at:` line so the
	// daemon's "stamp the first time we see it set" gate stays meaningful.
	noStamp := filepath.Join(t.TempDir(), "a.yaml")
	if err := SaveAs(noStamp, &Project{
		Description: "x", Branch: "feat/y", Status: StatusReady,
	}, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, _ := os.ReadFile(noStamp)
	if strings.Contains(string(raw), "created_at") {
		t.Errorf("nil CreatedAt should not emit created_at line; got:\n%s", string(raw))
	}

	// Setting it round-trips: stored, loaded, equal to the second.
	withStamp := filepath.Join(t.TempDir(), "b.yaml")
	now := time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC)
	if err := SaveAs(withStamp, &Project{
		Description: "x", Branch: "feat/y", Status: StatusReady, CreatedAt: &now,
	}, WriterDaemon); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	reloaded, err := Load(withStamp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.CreatedAt == nil || !reloaded.CreatedAt.Equal(now) {
		t.Errorf("CreatedAt = %v, want %v", reloaded.CreatedAt, now)
	}
}

func TestBaseBranchRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "project.yaml")
	src := &Project{
		Description: "x",
		Branch:      "feat/y",
		Status:      StatusReady,
		Repos: []Repo{
			{Org: "docker", Name: "mcpruntime", BaseBranch: "mcp-kit-hooks"},
			{Org: "docker", Name: "sandboxes"}, // no BaseBranch → omitted
		},
	}
	if err := SaveAs(dst, src, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(reloaded.Repos) != 2 {
		t.Fatalf("want 2 repos, got %d", len(reloaded.Repos))
	}
	if reloaded.Repos[0].BaseBranch != "mcp-kit-hooks" {
		t.Errorf("repo[0].BaseBranch = %q, want mcp-kit-hooks", reloaded.Repos[0].BaseBranch)
	}
	if reloaded.Repos[1].BaseBranch != "" {
		t.Errorf("repo[1].BaseBranch = %q, want empty", reloaded.Repos[1].BaseBranch)
	}
}

func TestEmptyFile(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "project.yaml")
	if err := Save(dst, &Project{}); err != nil {
		// Save of an empty Project writes a non-empty YAML; create the
		// true-empty case by truncating.
		t.Fatalf("Save empty: %v", err)
	}
	// Now create a truly empty file.
	empty := filepath.Join(t.TempDir(), "project.yaml")
	if err := writeEmpty(empty); err != nil {
		t.Fatalf("writeEmpty: %v", err)
	}
	p, err := Load(empty)
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if !p.Empty() {
		t.Errorf("Empty() = false for zero-byte file: %+v", p)
	}
}

func TestRepoShorthandUnmarshal(t *testing.T) {
	cases := []struct {
		name           string
		yaml           string
		wantOrg, wantN string
		wantBase       string
		wantErr        bool
	}{
		{"string shorthand", "repos:\n  - docker/desktop\nstatus: ready\n", "docker", "desktop", "", false},
		{"shorthand with base", "repos:\n  - docker/desktop@integration\nstatus: ready\n", "docker", "desktop", "integration", false},
		{"mapping form", "repos:\n  - org: docker\n    name: desktop\nstatus: ready\n", "docker", "desktop", "", false},
		{"missing slash", "repos:\n  - justname\nstatus: ready\n", "", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p Project
			err := yaml.Unmarshal([]byte(tc.yaml), &p)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got repos=%+v", p.Repos)
				}
				return
			}
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(p.Repos) != 1 {
				t.Fatalf("want 1 repo, got %d", len(p.Repos))
			}
			r := p.Repos[0]
			if r.Org != tc.wantOrg || r.Name != tc.wantN || r.BaseBranch != tc.wantBase {
				t.Errorf("got %+v, want {Org:%s Name:%s Base:%s}", r, tc.wantOrg, tc.wantN, tc.wantBase)
			}
		})
	}
}

func TestNewReposParsing(t *testing.T) {
	src := "" +
		"description: build a thing\n" +
		"repos:\n" +
		"  - docker/desktop\n" +
		"new_repos:\n" +
		"  - slimslenderslacks/weather-tui-madness\n" +
		"  - org: acme\n" +
		"    name: gizmo\n" +
		"    visibility: public\n" +
		"branch: main\n" +
		"status: ready\n"
	var p Project
	if err := yaml.Unmarshal([]byte(src), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(p.Repos) != 1 || p.Repos[0].Org != "docker" || p.Repos[0].Name != "desktop" {
		t.Errorf("repos = %+v", p.Repos)
	}
	if len(p.NewRepos) != 2 {
		t.Fatalf("want 2 new_repos, got %d: %+v", len(p.NewRepos), p.NewRepos)
	}
	// Shorthand form, default (empty) visibility.
	if p.NewRepos[0].Org != "slimslenderslacks" || p.NewRepos[0].Name != "weather-tui-madness" ||
		p.NewRepos[0].Visibility != "" {
		t.Errorf("new_repos[0] = %+v", p.NewRepos[0])
	}
	// Mapping form with explicit visibility.
	if p.NewRepos[1].Org != "acme" || p.NewRepos[1].Name != "gizmo" ||
		p.NewRepos[1].Visibility != "public" {
		t.Errorf("new_repos[1] = %+v", p.NewRepos[1])
	}
}

func TestArchiveFlagLoad(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{
			name: "archive true",
			yaml: "description: x\nbranch: feat/y\nstatus: working\narchive: true\n",
			want: true,
		},
		{
			name: "archive false",
			yaml: "description: x\nbranch: feat/y\nstatus: working\narchive: false\n",
			want: false,
		},
		{
			// The common case: a project file written before the flag existed.
			name: "key absent",
			yaml: "description: x\nbranch: feat/y\nstatus: working\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "project.yaml")
			if err := os.WriteFile(dst, []byte(tc.yaml), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			p, err := Load(dst)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if p.Archive != tc.want {
				t.Errorf("Archive = %v, want %v", p.Archive, tc.want)
			}
			// The other fields must survive alongside it.
			if p.Description != "x" || p.Branch != "feat/y" || p.Status != StatusWorking {
				t.Errorf("other fields disturbed: %+v", p)
			}
		})
	}
}

func TestArchiveOmitEmpty(t *testing.T) {
	// A project without the flag must re-save without adding an `archive:`
	// key, so files predating the flag stay byte-identical.
	dst := filepath.Join(t.TempDir(), "project.yaml")
	if err := SaveAs(dst, &Project{
		Description: "x", Branch: "feat/y", Status: StatusWorking,
	}, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "archive") {
		t.Errorf("false Archive should not emit an archive line; got:\n%s", string(raw))
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "project.yaml")
	src := &Project{
		Description: "x",
		Branch:      "feat/y",
		Status:      StatusWorking,
		Repos:       []Repo{{Org: "slimslenderslacks", Name: "workingman"}},
		Archive:     true,
	}
	if err := SaveAs(dst, src, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(raw), "archive: true") {
		t.Errorf("want `archive: true` on disk; got:\n%s", string(raw))
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reloaded.Archive {
		t.Errorf("Archive = false after round-trip")
	}
	// Nothing else may shift: the flag is independent of Status.
	if reloaded.Status != StatusWorking {
		t.Errorf("Status = %q, want working", reloaded.Status)
	}
	// SaveAs stamps the writer on the copy it writes, not on src.
	reloaded.UpdatedBy = src.UpdatedBy
	if !reflect.DeepEqual(src, reloaded) {
		t.Errorf("round-trip mismatch:\n src=%+v\n got=%+v", src, reloaded)
	}
}

func TestCleanupFlagLoad(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{
			name: "cleanup requested",
			yaml: "description: x\nbranch: feat/y\nstatus: working\ncleanup: true\n",
			want: true,
		},
		{
			// What the daemon writes when it clears a finished request.
			name: "cleanup false",
			yaml: "description: x\nbranch: feat/y\nstatus: working\ncleanup: false\n",
			want: false,
		},
		{
			// Every project file predating the flag.
			name: "key absent",
			yaml: "description: x\nbranch: feat/y\nstatus: working\n",
			want: false,
		},
		{
			// The mid-run shape: the agent has reported success but the daemon
			// hasn't cleared the request yet. The two flags are independent.
			name: "alongside archive",
			yaml: "description: x\nbranch: feat/y\nstatus: working\narchive: true\ncleanup: true\n",
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "project.yaml")
			if err := os.WriteFile(dst, []byte(tc.yaml), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			p, err := Load(dst)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if p.Cleanup != tc.want {
				t.Errorf("Cleanup = %v, want %v", p.Cleanup, tc.want)
			}
			// Requesting a cleanup must not disturb the status routing the
			// daemon falls back to once the request is cleared.
			if p.Description != "x" || p.Branch != "feat/y" || p.Status != StatusWorking {
				t.Errorf("other fields disturbed: %+v", p)
			}
		})
	}
}

func TestCleanupOmitEmpty(t *testing.T) {
	// No request → no `cleanup:` key, so files that have never had a cleanup
	// requested stay byte-identical.
	dst := filepath.Join(t.TempDir(), "project.yaml")
	if err := SaveAs(dst, &Project{
		Description: "x", Branch: "feat/y", Status: StatusWorking,
	}, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "cleanup") {
		t.Errorf("false Cleanup should not emit a cleanup line; got:\n%s", string(raw))
	}
}

func TestCleanupRoundTrip(t *testing.T) {
	// The `:cleanup` write: flag set, saved as the agent so the daemon's
	// own-write filter doesn't swallow the fsnotify event.
	dst := filepath.Join(t.TempDir(), "project.yaml")
	src := &Project{
		Description: "x",
		Branch:      "feat/y",
		Status:      StatusWorking,
		Repos:       []Repo{{Org: "slimslenderslacks", Name: "workingman"}},
		Cleanup:     true,
	}
	if err := SaveAs(dst, src, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(raw), "cleanup: true") {
		t.Errorf("want `cleanup: true` on disk; got:\n%s", string(raw))
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reloaded.Cleanup {
		t.Errorf("Cleanup = false after round-trip")
	}
	if reloaded.UpdatedBy != WriterAgent {
		t.Errorf("UpdatedBy = %q, want agent (the daemon ignores its own writes)", reloaded.UpdatedBy)
	}
	if reloaded.Status != StatusWorking {
		t.Errorf("Status = %q, want working — cleanup is a flag, not a status", reloaded.Status)
	}
	reloaded.UpdatedBy = src.UpdatedBy
	if !reflect.DeepEqual(src, reloaded) {
		t.Errorf("round-trip mismatch:\n src=%+v\n got=%+v", src, reloaded)
	}

	// The daemon's clear: same file, flag off, written as the daemon.
	cleared := *reloaded
	cleared.Cleanup = false
	if err := Save(dst, &cleared); err != nil {
		t.Fatalf("Save: %v", err)
	}
	after, err := Load(dst)
	if err != nil {
		t.Fatalf("Load after clear: %v", err)
	}
	if after.Cleanup {
		t.Errorf("Cleanup still true after the daemon cleared it")
	}
	if after.UpdatedBy != WriterDaemon {
		t.Errorf("UpdatedBy = %q, want daemon", after.UpdatedBy)
	}
	if after.Status != StatusWorking {
		t.Errorf("Status = %q after clear, want working", after.Status)
	}
}

func TestCronStopCondition(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)

	cases := []struct {
		name          string
		p             Project
		wantExpired   bool
		wantUnbounded bool
		// wantReason is a substring the stop reason must name, so the audit
		// entry says which condition tripped. Empty when nothing tripped.
		wantReason string
	}{
		{
			name:          "no cron at all",
			p:             Project{},
			wantExpired:   false,
			wantUnbounded: false,
		},
		{
			// The case the daemon refuses to register.
			name:          "cron with no stop condition",
			p:             Project{Cron: "@every 1s"},
			wantExpired:   false,
			wantUnbounded: true,
		},
		{
			name:        "deadline passed",
			p:           Project{Cron: "@every 1s", CronUntil: &past},
			wantExpired: true,
			wantReason:  "cron_until",
		},
		{
			name:        "deadline not passed",
			p:           Project{Cron: "@every 1s", CronUntil: &future},
			wantExpired: false,
		},
		{
			name:        "run limit reached",
			p:           Project{Cron: "@every 1s", CronMaxRuns: 3, CronRuns: 3},
			wantExpired: true,
			wantReason:  "cron_max_runs",
		},
		{
			// >= not ==, so an overshoot (a counter bumped past the limit by an
			// edited file) still stops.
			name:        "run limit exceeded",
			p:           Project{Cron: "@every 1s", CronMaxRuns: 3, CronRuns: 9},
			wantExpired: true,
			wantReason:  "cron_max_runs",
		},
		{
			name:        "run limit not reached",
			p:           Project{Cron: "@every 1s", CronMaxRuns: 3, CronRuns: 2},
			wantExpired: false,
		},
		{
			// A counter with no limit set is not a stop condition on its own.
			name:          "runs without a limit",
			p:             Project{Cron: "@every 1s", CronRuns: 100},
			wantExpired:   false,
			wantUnbounded: true,
		},
		{
			name:        "both set, deadline trips first",
			p:           Project{Cron: "@every 1s", CronUntil: &past, CronMaxRuns: 10, CronRuns: 1},
			wantExpired: true,
			wantReason:  "cron_until",
		},
		{
			name:        "both set, run limit trips first",
			p:           Project{Cron: "@every 1s", CronUntil: &future, CronMaxRuns: 10, CronRuns: 10},
			wantExpired: true,
			wantReason:  "cron_max_runs",
		},
		{
			name:        "both set, neither trips",
			p:           Project{Cron: "@every 1s", CronUntil: &future, CronMaxRuns: 10, CronRuns: 4},
			wantExpired: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := tc.p.CronStopReason()
			if got := tc.p.CronExpired(); got != tc.wantExpired {
				t.Errorf("CronExpired() = %v, want %v (reason %q)", got, tc.wantExpired, reason)
			}
			if tc.wantReason == "" {
				if reason != "" {
					t.Errorf("CronStopReason() = %q, want empty", reason)
				}
			} else if !strings.Contains(reason, tc.wantReason) {
				t.Errorf("CronStopReason() = %q, want it to name %q", reason, tc.wantReason)
			}
			if got := tc.p.CronUnbounded(); got != tc.wantUnbounded {
				t.Errorf("CronUnbounded() = %v, want %v", got, tc.wantUnbounded)
			}
		})
	}
}

func TestCronFieldsRoundTripAndOmitEmpty(t *testing.T) {
	// A project without the new fields must not grow the keys, so files
	// predating them stay byte-identical.
	bare := filepath.Join(t.TempDir(), "project.yaml")
	if err := SaveAs(bare, &Project{
		Description: "x", Branch: "feat/y", Status: StatusWorking, Cron: "@every 1h",
	}, WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	raw, err := os.ReadFile(bare)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, key := range []string{"cron_until", "cron_max_runs", "cron_runs"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("unset %s should not be emitted; got:\n%s", key, string(raw))
		}
	}

	dst := filepath.Join(t.TempDir(), "project.yaml")
	until := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	src := &Project{
		Description: "x",
		Branch:      "feat/y",
		Status:      StatusWorking,
		Repos:       []Repo{{Org: "slimslenderslacks", Name: "workingman"}},
		Cron:        "@every 1h",
		CronUntil:   &until,
		CronMaxRuns: 24,
		CronRuns:    3,
	}
	if err := SaveAs(dst, src, WriterDaemon); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	reloaded, err := Load(dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.CronUntil == nil || !reloaded.CronUntil.Equal(until) {
		t.Errorf("CronUntil = %v, want %v", reloaded.CronUntil, until)
	}
	if reloaded.CronMaxRuns != 24 || reloaded.CronRuns != 3 {
		t.Errorf("CronMaxRuns/CronRuns = %d/%d, want 24/3", reloaded.CronMaxRuns, reloaded.CronRuns)
	}
	// Compare the rest structurally. CronUntil is checked with Equal above and
	// then aliased, because a round-tripped time.Time is only Equal, never
	// DeepEqual, to the original (the internal wall/monotonic representation
	// differs). Same normalization as UpdatedBy, which SaveAs stamps.
	reloaded.CronUntil = src.CronUntil
	reloaded.UpdatedBy = src.UpdatedBy
	if !reflect.DeepEqual(src, reloaded) {
		t.Errorf("round-trip mismatch:\n src=%+v\n got=%+v", src, reloaded)
	}
}

func TestEmptyIgnoresNewReposPresence(t *testing.T) {
	// A project that carries only new_repos is NOT empty — it's a populated
	// intent the daemon should act on.
	p := Project{NewRepos: []Repo{{Org: "x", Name: "y"}}}
	if p.Empty() {
		t.Errorf("project with new_repos should not be Empty()")
	}
}

// TestSaveAsNeverExposesPartialFile guards the atomic-replace behaviour: a
// concurrent reader (the daemon's fsnotify handler) must never see the project
// file truncated, because an empty file reads as "unpopulated" and dispatches a
// project agent.
func TestSaveAsNeverExposesPartialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "project.yaml")
	p := &Project{Description: "d", Branch: "b", Status: StatusIdle}
	if err := SaveAs(path, p, WriterAgent); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
				t.Errorf("observed missing/empty project file (err=%v, len=%d)", err, len(data))
				return
			}
		}
	}()
	for i := 0; i < 500; i++ {
		if err := SaveAs(path, p, WriterAgent); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	<-done
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestMigrateLegacyRenamesHiddenProjectFile(t *testing.T) {
	root := t.TempDir()
	legacyDir := filepath.Join(root, "old")
	bothDir := filepath.Join(root, "both")
	for _, d := range []string{legacyDir, bothDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(legacyDir, LegacyFileName), []byte("status: ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, LegacyFileName), []byte("status: ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, FileName), []byte("status: working\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	migrated, err := MigrateLegacy(root)
	if err != nil {
		t.Fatalf("MigrateLegacy: %v", err)
	}
	want := filepath.Join(legacyDir, FileName)
	if len(migrated) != 1 || migrated[0] != want {
		t.Fatalf("migrated = %v, want [%s]", migrated, want)
	}
	if _, err := os.Stat(filepath.Join(legacyDir, LegacyFileName)); !os.IsNotExist(err) {
		t.Errorf("legacy file still present after migration: %v", err)
	}
	p, err := Load(filepath.Join(bothDir, FileName))
	if err != nil || p.Status != "working" {
		t.Errorf("existing %s was clobbered: %+v, %v", FileName, p, err)
	}
	if got := CanonicalPath(filepath.Join(legacyDir, LegacyFileName)); got != want {
		t.Errorf("CanonicalPath = %q, want %q", got, want)
	}
}

// harness: round-trips, and stays out of a file that does not set it.
func TestHarnessRoundTrip(t *testing.T) {
	p, err := Parse("p", []byte("description: x\nharness: claude-acp-java\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Harness != "claude-acp-java" {
		t.Errorf("Harness = %q", p.Harness)
	}
	path := filepath.Join(t.TempDir(), FileName)
	if err := Save(path, &Project{Description: "x"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "harness") {
		t.Errorf("an unset harness was written:\n%s", data)
	}
}
