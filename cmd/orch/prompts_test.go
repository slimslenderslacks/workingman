package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/prompts"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// promptsEnv is a getenv with HOME and XDG_CONFIG_HOME in a temp dir and no
// $WORKINGMAN_PROMPTS_DIR, so no test reads a real prompt dir.
func promptsEnv(t *testing.T, kv ...string) func(string) string {
	t.Helper()
	env := map[string]string{"HOME": t.TempDir()}
	for i := 0; i+1 < len(kv); i += 2 {
		env[kv[i]] = kv[i+1]
	}
	return func(k string) string { return env[k] }
}

func runPromptsCmd(t *testing.T, getenv func(string) string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	var code int
	switch args[0] {
	case "export":
		code = runPromptsExport(args[1:], getenv, &out, &errb)
	case "check":
		code = runPromptsCheck(args[1:], getenv, &out, &errb)
	case "which":
		code = runPromptsWhich(args[1:], getenv, &out, &errb)
	case "diff":
		code = runPromptsDiff(args[1:], getenv, &out, &errb)
	case "render":
		code = runPromptsRender(args[1:], getenv, &out, &errb)
	default:
		code = runPrompts(args, &out, &errb)
	}
	return code, out.String(), errb.String()
}

// `orch prompts check --dir ./prompts` passes on the shipped defaults: the
// top-level prompts/ dir, copied to a temp dir (no test may build a store
// over a dir outside it), checked as an override layer of the embedded set.
func TestPromptsCheckShippedDefaults(t *testing.T) {
	dir := t.TempDir()
	files, err := filepath.Glob(filepath.Join("..", "..", "prompts", "*.tmpl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates in ../../prompts: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errb := runPromptsCmd(t, promptsEnv(t), "check", "--dir", dir)
	if code != 0 || !strings.HasPrefix(out, "ok ") || strings.Contains(out, "warning:") {
		t.Fatalf("check --dir prompts = %d\nstdout:\n%s\nstderr:\n%s", code, out, errb)
	}
}

// export writes every embedded template with its header, refuses to
// overwrite (writing nothing), and an unedited export renders exactly as the
// embedded default and checks clean.
func TestPromptsExport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "prompts")
	env := promptsEnv(t)
	code, out, errb := runPromptsCmd(t, env, "export", "--dir", dir)
	if code != 0 {
		t.Fatalf("export = %d: %s", code, errb)
	}
	embedded := embeddedTemplates()
	versions := embeddedVersions()
	for _, f := range embedded {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		h, body, ok := parseExportHeader(b)
		def, _ := fs.ReadFile(defaults.FS, f)
		if !ok || h.BasedOn != prompts.ShortVersion(versions[f]) || h.BasedOn == "" || h.DataVersion != prompts.DataVersion || string(body) != string(def) {
			t.Errorf("%s: header %+v ok=%v; body same as embedded: %v", f, h, ok, string(body) == string(def))
		}
		if !strings.HasPrefix(string(b), "{{/* workingman-prompt based-on="+h.BasedOn+" data-version=") {
			t.Errorf("%s starts %q", f, strings.SplitN(string(b), "\n", 2)[0])
		}
	}
	if n := strings.Count(out, "wrote "); n != len(embedded) {
		t.Errorf("wrote %d files, want %d:\n%s", n, len(embedded), out)
	}

	store, err := prompts.NewStore(prompts.DirLayer(dir), prompts.EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range prompts.Fixtures(agent.TaskAgent) {
		got, err := store.Render(agent.TaskAgent, f.Data)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := prompts.Render(agent.TaskAgent, f.Data)
		if got.Text != want {
			t.Errorf("fixture %s: an unedited export renders differently from the embedded default", f.Name)
		}
	}
	if code, out, _ := runPromptsCmd(t, env, "check", "--dir", dir); code != 0 || strings.Contains(out, "warning:") {
		t.Errorf("check of an export = %d:\n%s", code, out)
	}

	// A second export of one existing and one new file writes neither.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "task.tmpl"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errb = runPromptsCmd(t, env, "export", "--dir", other, "commit", "task")
	if code != 1 || !strings.Contains(errb, "refusing to overwrite") {
		t.Errorf("export over a file = %d: %s", code, errb)
	}
	if b, _ := os.ReadFile(filepath.Join(other, "task.tmpl")); string(b) != "mine\n" {
		t.Errorf("task.tmpl overwritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(other, "commit.tmpl")); err == nil {
		t.Error("commit.tmpl was written although the export was refused")
	}
	if code, _, errb := runPromptsCmd(t, env, "export", "--dir", other, "nosuch"); code != 2 || !strings.Contains(errb, "no embedded template nosuch.tmpl") {
		t.Errorf("export nosuch = %d: %s", code, errb)
	}

	// The default dir is ~/.config/workingman/prompts, honouring XDG_CONFIG_HOME.
	xdg := t.TempDir()
	if code, _, errb := runPromptsCmd(t, promptsEnv(t, "XDG_CONFIG_HOME", xdg), "export", "task"); code != 0 {
		t.Fatalf("export task = %d: %s", code, errb)
	}
	if _, err := os.Stat(filepath.Join(xdg, "workingman", "prompts", "task.tmpl")); err != nil {
		t.Error(err)
	}
}

// check fails on a template that does not execute against a fixture, and
// warns on an unknown name and an export header for another data version.
func TestPromptsCheckReportsErrorsAndWarnings(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"commit.tmpl": "{{.NoSuchField}}\n"})
	code, out, _ := runPromptsCmd(t, promptsEnv(t), "check", "--dir", dir)
	if code != 1 || !strings.Contains(out, "error: ") || !strings.Contains(out, "NoSuchField") || !strings.Contains(out, "FAIL ") {
		t.Errorf("check of a bad template = %d:\n%s", code, out)
	}

	dir = t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{
		"tsk.tmpl":  "typo\n",
		"task.tmpl": exportHeader{BasedOn: "abc", DataVersion: prompts.DataVersion + 1}.String() + mustEmbedded(t, "task.tmpl"),
	})
	code, out, _ = runPromptsCmd(t, promptsEnv(t), "check", "--dir", dir)
	if code != 0 || !strings.Contains(out, "tsk.tmpl: not an embedded template name") || !strings.Contains(out, "written for data version 2") {
		t.Errorf("check with warnings = %d:\n%s", code, out)
	}

	// With no --dir it checks the dirs orch daemon would use.
	code, out, _ = runPromptsCmd(t, promptsEnv(t, promptsDirEnv, dir), "check")
	if code != 0 || !strings.Contains(out, "ok "+dir+", embedded@") {
		t.Errorf("check from the env = %d:\n%s", code, out)
	}
}

func mustEmbedded(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(defaults.FS, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// which resolves offline from --prompts-dir, naming the layer each template
// comes from and the layers it shadows.
func TestPromptsWhichOffline(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": mustEmbedded(t, "task.tmpl") + "more\n"})
	code, out, errb := runPromptsCmd(t, promptsEnv(t), "which", "--prompts-dir", dir)
	if code != 0 {
		t.Fatalf("which = %d: %s", code, errb)
	}
	if !strings.Contains(out, "from: offline") || !strings.Contains(out, "layers (highest first): "+dir+", embedded@") {
		t.Errorf("which header:\n%s", out)
	}
	var task, commit string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "task.tmpl "):
			task = line
		case strings.HasPrefix(line, "commit.tmpl "):
			commit = line
		}
	}
	if !strings.Contains(task, dir) || !strings.HasSuffix(task, "embedded") {
		t.Errorf("task.tmpl row: %q", task)
	}
	if f := strings.Fields(commit); len(f) != 4 || f[1] != "embedded" || f[3] != "-" {
		t.Errorf("commit.tmpl row: %q", commit)
	}

	code, out, _ = runPromptsCmd(t, promptsEnv(t), "which", "--offline", "--json", "commit")
	var res prompts.Resolution
	if err := json.Unmarshal([]byte(out), &res); code != 0 || err != nil || len(res.Templates) != 1 || res.Templates[0].Template != "commit.tmpl" {
		t.Errorf("which --json commit = %d %v: %s", code, err, out)
	}
	if code, _, errb := runPromptsCmd(t, promptsEnv(t), "which", "--offline", "nosuch"); code != 1 || !strings.Contains(errb, "no template nosuch.tmpl") {
		t.Errorf("which nosuch = %d: %s", code, errb)
	}
}

// which asks the running daemon's API first, and falls back to offline
// resolution when no daemon answers.
func TestPromptsWhichAsksDaemon(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), ".workingman", "sessions")
	dir := filepath.Dir(sessions)
	tok, _, err := api.EnsureToken(api.TokenPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	want := prompts.Resolution{
		Layers:    []string{"/daemon/prompts", "embedded@1.2.3"},
		Templates: []prompts.TemplateResolution{{Template: "task.tmpl", Layer: "/daemon/prompts", Source: "/daemon/prompts/task.tmpl", Version: strings.Repeat("ab", 32)}},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.Prefix+"/prompts" || r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(want)
	}))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	env := promptsEnv(t)
	code, out, errb := runPromptsCmd(t, env, "which", "--sessions-root", sessions, "--api-listen", u.Host)
	if code != 0 || !strings.Contains(out, "from: the daemon at "+u.Host) || !strings.Contains(out, "/daemon/prompts") || !strings.Contains(out, "abababababab") {
		t.Errorf("which via the API = %d\n%s\n%s", code, out, errb)
	}

	ts.Close()
	code, out, errb = runPromptsCmd(t, env, "which", "--sessions-root", sessions, "--api-listen", u.Host)
	if code != 0 || !strings.Contains(errb, "resolving offline") || !strings.Contains(out, "from: offline") {
		t.Errorf("which with the daemon down = %d\n%s\n%s", code, out, errb)
	}
}

// diff shows an override against the embedded default and, from the
// based-on header and the prompt history, the upstream changes since export.
func TestPromptsDiff(t *testing.T) {
	// An "older" embedded task.tmpl, recorded in a history as a render
	// would record it.
	old := strings.Replace(mustEmbedded(t, "task.tmpl"), "You are a task agent", "You were a task agent", 1)
	oldDir := t.TempDir()
	prompts.WriteTestFiles(t, oldDir, map[string]string{"task.tmpl": old})
	history := t.TempDir()
	oldStore, err := prompts.NewStoreWithOptions(prompts.Options{History: prompts.NewHistory(history), Logf: t.Logf}, prompts.DirLayer(oldDir), prompts.EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	r, err := oldStore.Render(agent.TaskAgent, prompts.Fixtures(agent.TaskAgent)[0].Data)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{
		"task.tmpl":   exportHeader{BasedOn: r.ShortVersion(), DataVersion: prompts.DataVersion}.String() + old + "house rule\n",
		"commit.tmpl": exportHeader{BasedOn: prompts.ShortVersion(embeddedVersions()["commit.tmpl"]), DataVersion: prompts.DataVersion}.String() + mustEmbedded(t, "commit.tmpl"),
		"custom.tmpl": "mine\n",
	})
	code, out, errb := runPromptsCmd(t, promptsEnv(t), "diff", "--prompts-dir", dir, "--history-dir", history)
	if code != 0 {
		t.Fatalf("diff = %d: %s", code, errb)
	}
	for _, want := range []string{
		"--- embedded/task.tmpl\n+++ " + filepath.Join(dir, "task.tmpl") + "\n",
		"-You are a task agent",
		"+You were a task agent",
		"+house rule\n",
		"task.tmpl: embedded changed since you exported (based-on " + r.ShortVersion(),
		"upstream changes since " + r.ShortVersion() + " you have not taken",
		"--- embedded@" + r.ShortVersion() + "/task.tmpl\n+++ embedded/task.tmpl\n",
		"commit.tmpl: same as the embedded default",
		"commit.tmpl: based on the current embedded version",
		"custom.tmpl: no embedded default",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("diff lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "escalation.tmpl\n") {
		t.Errorf("diff shows an unchanged escalation.tmpl:\n%s", out)
	}

	code, out, _ = runPromptsCmd(t, promptsEnv(t), "diff", "--prompts-dir", dir, "--history-dir", history, "commit")
	if code != 0 || strings.Contains(out, "task.tmpl") || !strings.Contains(out, "commit.tmpl") {
		t.Errorf("diff commit = %d:\n%s", code, out)
	}
}

func TestWriteUnifiedDiff(t *testing.T) {
	a := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"
	b := "1\n2\nthree\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13"
	var out bytes.Buffer
	writeUnifiedDiff(&out, "a", "b", a, b)
	want := `--- a
+++ b
@@ -1,6 +1,6 @@
 1
 2
-3
+three
 4
 5
 6
@@ -10,3 +10,4 @@
 10
 11
 12
+13
\ No newline at end of file
`
	if out.String() != want {
		t.Errorf("diff:\n%s\nwant:\n%s", out.String(), want)
	}
	out.Reset()
	writeUnifiedDiff(&out, "a", "b", a, a)
	if out.Len() != 0 {
		t.Errorf("diff of equal texts: %q", out.String())
	}
}

// render renders a kind with a fixture, or with a real task file's launch
// data, from the prompt dirs above the embedded defaults.
func TestPromptsRender(t *testing.T) {
	dir := t.TempDir()
	prompts.WriteTestFiles(t, dir, map[string]string{"task.tmpl": "custom {{.TaskName}} attempt {{.Attempt}} in {{.Workspace}} {{.TaskPath}} {{.TaskBranch}}\n"})
	env := promptsEnv(t, promptsDirEnv, dir)

	code, out, errb := runPromptsCmd(t, env, "render", "task", "--fixture", "retry")
	f, _ := prompts.FixtureData(agent.TaskAgent, "retry")
	if code != 0 || out != "custom "+f.TaskName+" attempt 1 in "+f.Workspace+" "+f.TaskPath+" "+f.TaskBranch+"\n" {
		t.Errorf("render task --fixture retry = %d %q: %s", code, out, errb)
	}
	if !strings.Contains(errb, "fixture task/retry template_version=") || !strings.Contains(errb, "task.tmpl:"+filepath.Join(dir, "task.tmpl")) {
		t.Errorf("render metadata: %s", errb)
	}

	code, out, errb = runPromptsCmd(t, promptsEnv(t), "render", "planning")
	want, _ := prompts.Render(agent.PlanningAgent, prompts.Fixtures(agent.PlanningAgent)[0].Data)
	if code != 0 || out != want {
		t.Errorf("render planning = %d: %s", code, errb)
	}

	root := t.TempDir()
	prompts.WriteTestFiles(t, root, map[string]string{
		"proj/project.yaml":     "description: d\nbranch: feat\nstatus: working\nrepos:\n  - org: o\n    name: r\n",
		"proj/tasks/build.yaml": "name: build\ndescription: b\nstatus: ready\nattempts: 3\n",
	})
	taskPath := filepath.Join(root, "proj", "tasks", "build.yaml")
	code, out, errb = runPromptsCmd(t, env, "render", "task", "--task", taskPath, "--workspace", "/ws/feat")
	if code != 0 || out != "custom build attempt 3 in /ws/feat/.worktrees/build "+taskPath+" wm/feat/build\n" {
		t.Errorf("render --task = %d %q: %s", code, out, errb)
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"render", "nosuch"}, "unknown kind"},
		{[]string{"render", "task", "--fixture", "nope"}, "fixtures: first-attempt"},
		{[]string{"render", "task", "--fixture", "retry", "--task", taskPath}, "exclusive"},
		{[]string{"render", "planning", "--task", taskPath}, "only task and commit"},
	} {
		if code, _, errb := runPromptsCmd(t, env, c.args...); code == 0 || !strings.Contains(errb, c.want) {
			t.Errorf("%q = %d: %s", c.args, code, errb)
		}
	}
}

// show prints a stored version: its manifest and files, or one file.
func TestPromptsShow(t *testing.T) {
	history := t.TempDir()
	store, err := prompts.NewStoreWithOptions(prompts.Options{History: prompts.NewHistory(history), Logf: t.Logf}, prompts.EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Render(agent.CommitAgent, prompts.Fixtures(agent.CommitAgent)[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runPromptsShow([]string{"--history-dir", history, r.ShortVersion()}, &out, &errb); code != 0 {
		t.Fatalf("show = %d: %s", code, errb.String())
	}
	for _, want := range []string{"version:      " + r.TemplateVersion, "kind:         commit", "==> commit.tmpl (embedded@", mustEmbedded(t, "commit.tmpl")} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if code := runPromptsShow([]string{r.ShortVersion(), "--history-dir", history, "--template", "commit"}, &out, &errb); code != 0 || out.String() != mustEmbedded(t, "commit.tmpl") {
		t.Errorf("show --template commit = %d: %q", code, out.String())
	}
	errb.Reset()
	if code := runPromptsShow([]string{"--history-dir", history, "0123456789ab"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "not in the prompt history") {
		t.Errorf("show of an unknown version = %d: %s", code, errb.String())
	}
}

// `orch prompts` lists its subcommands; `orch -h` lists `orch prompts`.
func TestPromptsUsage(t *testing.T) {
	code, out, _ := runPromptsCmd(t, promptsEnv(t), "-h")
	if code != 0 {
		t.Fatalf("orch prompts -h = %d", code)
	}
	for _, sub := range []string{"export [--dir d] [name...]", "check [--dir d]", "which [name]", "diff [name]", "render <kind> [--fixture f | --task path]", "show <version>", "reload [--kind k] [--session id] [--policy p]"} {
		if !strings.Contains(out, "orch prompts "+sub) {
			t.Errorf("orch prompts -h does not mention %q:\n%s", sub, out)
		}
	}
	if code, _, errb := runPromptsCmd(t, promptsEnv(t), "bogus"); code != 2 || !strings.Contains(errb, `unknown subcommand "bogus"`) {
		t.Errorf("orch prompts bogus = %d: %s", code, errb)
	}
	if !strings.Contains(usageHeader, "orch prompts <subcommand>") {
		t.Errorf("orch -h does not mention orch prompts:\n%s", usageHeader)
	}
}
