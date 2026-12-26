package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

const javaHarnesses = `harnesses:
  - name: claude-acp-java
    agent: claude
    image: ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21
    description: >
      Claude Code with JDK 21.
    tools: [java, mvn, gradle]
  - name: codex-node
    agent: codex
    image: ghcr.io/acme/codex-acp-node:0.1.0-node24
    role_hook: false
    prewarm: false
  - name: claude-acp-kit
    agent: claude
    image: ghcr.io/acme/claude-kit:1
    kit: inherit
`

type eventLog struct{ events []string }

func (l *eventLog) log(event string, kv ...string) {
	l.events = append(l.events, event+" "+strings.Join(kv, " "))
}

func (l *eventLog) count(event string) int {
	n := 0
	for _, e := range l.events {
		if strings.HasPrefix(e, event+" ") {
			n++
		}
	}
	return n
}

// writeHarnesses writes content to path with a distinct mtime, so a rewrite
// within the clock's resolution still changes the fingerprint.
func writeHarnesses(t *testing.T, path, content string, n int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(1_700_000_000+int64(n), 0)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryBuiltinsWithoutFile(t *testing.T) {
	for _, hf := range []*HarnessFile{nil, NewHarnessFile("", nil), NewHarnessFile(filepath.Join(t.TempDir(), "missing.yaml"), nil)} {
		r := &Runner{Image: "acp:1", Kit: "kit", CodexImage: "codex:2", HarnessFile: hf}
		g := r.Registry()
		if got := g.Names(); !reflect.DeepEqual(got, []string{task.HarnessDefault, task.HarnessCodex}) {
			t.Fatalf("Names = %q", got)
		}
		want := []Harness{
			{Name: task.HarnessDefault, Agent: AgentClaude, Kit: "kit", Image: "acp:1", RoleHook: true, Prewarm: true},
			{Name: task.HarnessCodex, Agent: AgentCodex, Image: "codex:2", RoleHook: true, Prewarm: true},
		}
		if got := g.Harnesses(); !reflect.DeepEqual(got, want) {
			t.Errorf("Harnesses = %+v, want %+v", got, want)
		}
		if h, err := g.Lookup(""); err != nil || h.Name != task.HarnessDefault {
			t.Errorf("Lookup(\"\") = %+v, %v", h, err)
		}
		if _, err := g.Lookup("claude-acp-java"); err == nil || !strings.Contains(err.Error(), "unknown harness") || !strings.Contains(err.Error(), "available: claude-acp, codex-acp") {
			t.Errorf("Lookup(unknown) err = %v", err)
		}
	}
	// No image or kit: claude-acp is listed but cannot launch; codex-acp can.
	g := (&Runner{}).Registry()
	if _, err := g.Lookup(task.HarnessDefault); err == nil || !strings.Contains(err.Error(), "requires Image") {
		t.Errorf("Lookup(claude-acp) with no image err = %v", err)
	}
	if hs := g.Harnesses(); len(hs) != 1 || hs[0].Name != task.HarnessCodex || hs[0].Image != DefaultCodexImage {
		t.Errorf("Harnesses = %+v", hs)
	}
}

func TestRegistryFileEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, path, javaHarnesses, 0)
	var l eventLog
	r := &Runner{Image: "acp:1", Kit: "daemon-kit", HarnessFile: NewHarnessFile(path, l.log)}
	g := r.Registry()
	if got, want := g.Names(), []string{task.HarnessDefault, task.HarnessCodex, "claude-acp-java", "codex-node", "claude-acp-kit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Names = %q, want %q", got, want)
	}
	java, err := g.Lookup("claude-acp-java")
	want := Harness{Name: "claude-acp-java", Agent: AgentClaude, Image: "ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21", RoleHook: true,
		Description: "Claude Code with JDK 21.", Tools: []string{"java", "mvn", "gradle"}, Prewarm: true}
	if err != nil || !reflect.DeepEqual(java, want) {
		t.Errorf("claude-acp-java = %+v, %v; want %+v (kit none by default)", java, err, want)
	}
	if h, _ := g.Lookup("codex-node"); !h.IsCodex() || h.RoleHook || h.Prewarm || h.Kit != "" {
		t.Errorf("codex-node = %+v", h)
	}
	if h, _ := g.Lookup("claude-acp-kit"); h.Kit != "daemon-kit" {
		t.Errorf("kit: inherit = %q, want the daemon's kit", h.Kit)
	}
	if err := r.CheckHarness("claude-acp-java"); err != nil {
		t.Errorf("CheckHarness = %v", err)
	}
	if l.count("harness_registry_loaded") != 1 || l.count("harness_registry_invalid") != 0 {
		t.Errorf("events = %q", l.events)
	}
	// Unchanged: not re-read, not re-logged.
	r.Registry()
	if l.count("harness_registry_loaded") != 1 {
		t.Errorf("unchanged file re-loaded: %q", l.events)
	}
	// Changed: picked up without a restart.
	writeHarnesses(t, path, "harnesses:\n  - name: claude-acp-node\n    agent: claude\n    image: ghcr.io/acme/node:24\n", 1)
	if got := r.Registry().Names(); !reflect.DeepEqual(got, []string{task.HarnessDefault, task.HarnessCodex, "claude-acp-node"}) {
		t.Errorf("after edit Names = %q", got)
	}
	// Removed: back to the built-ins.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := r.Registry().Names(); len(got) != 2 {
		t.Errorf("after remove Names = %q", got)
	}
}

func TestRegistryKeepsLastKnownGood(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, path, javaHarnesses, 0)
	var l eventLog
	r := &Runner{Image: "acp:1", HarnessFile: NewHarnessFile(path, l.log)}
	good := r.Registry().Names()

	writeHarnesses(t, path, "harnesses:\n  - name: Bad_Name\n    agent: claude\n    image: x:1\n", 1)
	if got := r.Registry().Names(); !reflect.DeepEqual(got, good) {
		t.Errorf("invalid file: Names = %q, want last good %q", got, good)
	}
	r.Registry()
	if n := l.count("harness_registry_invalid"); n != 1 {
		t.Errorf("harness_registry_invalid logged %d times, want once per change: %q", n, l.events)
	}
	writeHarnesses(t, path, "harnesses: [", 2)
	if got := r.Registry().Names(); !reflect.DeepEqual(got, good) {
		t.Errorf("unparsable file: Names = %q, want last good %q", got, good)
	}
	if n := l.count("harness_registry_invalid"); n != 2 {
		t.Errorf("harness_registry_invalid logged %d times: %q", n, l.events)
	}
	writeHarnesses(t, path, "harnesses:\n  - name: fixed\n    agent: claude\n    image: x:1\n", 3)
	if got := r.Registry().Names(); !reflect.DeepEqual(got, []string{task.HarnessDefault, task.HarnessCodex, "fixed"}) {
		t.Errorf("fixed file: Names = %q", got)
	}

	// Invalid at startup: no entries, logged.
	bad := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, bad, "harnesses:\n  - name: x\n", 0)
	var l2 eventLog
	r2 := &Runner{Image: "acp:1", HarnessFile: NewHarnessFile(bad, l2.log)}
	if l2.count("harness_registry_invalid") != 1 || len(r2.Registry().Names()) != 2 {
		t.Errorf("invalid at startup: events %q, names %q", l2.events, r2.Registry().Names())
	}
}

func TestParseHarnessesValidation(t *testing.T) {
	cases := []struct {
		name, yaml, wantErr string
	}{
		{"not kebab", "harnesses:\n  - {name: claude_java, agent: claude, image: a:1}\n", "kebab-case"},
		{"upper", "harnesses:\n  - {name: Java, agent: claude, image: a:1}\n", "kebab-case"},
		{"trailing dash", "harnesses:\n  - {name: java-, agent: claude, image: a:1}\n", "kebab-case"},
		{"no name", "harnesses:\n  - {agent: claude, image: a:1}\n", "name is required"},
		{"duplicate", "harnesses:\n  - {name: java, agent: claude, image: a:1}\n  - {name: java, agent: codex, image: b:1}\n", "duplicate"},
		{"built-in claude", "harnesses:\n  - {name: claude-acp, agent: claude, image: a:1}\n", "redefines a built-in"},
		{"built-in codex", "harnesses:\n  - {name: codex-acp, agent: codex, image: a:1}\n", "redefines a built-in"},
		{"unknown agent", "harnesses:\n  - {name: java, agent: gemini, image: a:1}\n", `agent "gemini"`},
		{"no agent", "harnesses:\n  - {name: java, image: a:1}\n", `agent ""`},
		{"no image", "harnesses:\n  - {name: java, agent: claude}\n", "image is required"},
		{"codex kit", "harnesses:\n  - {name: cx, agent: codex, image: a:1, kit: inherit}\n", "takes no kit"},
		{"unknown key", "harnesses:\n  - {name: java, agent: claude, image: a:1, role-hook: false}\n", "role-hook"},
	}
	for _, tc := range cases {
		if _, _, err := ParseHarnesses([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
		}
	}
	if hs, w, err := ParseHarnesses(nil); err != nil || hs != nil || w != nil {
		t.Errorf("empty file = %v, %v, %v", hs, w, err)
	}
	hs, _, err := ParseHarnesses([]byte("harnesses:\n  - {name: java, agent: claude, image: a:1, kit: none}\n  - {name: java-kit, agent: claude, image: a:1, kit: ./kits/java}\n"))
	if err != nil || hs[0].Kit != "" || hs[1].Kit != "./kits/java" {
		t.Errorf("kits = %+v, %v", hs, err)
	}
}

func TestParseHarnessesMutableTagWarnings(t *testing.T) {
	for image, mutable := range map[string]bool{
		"ghcr.io/acme/java:latest":       true,
		"ghcr.io/acme/java":              true,
		"localhost:5000/java":            true,
		"localhost:5000/java:1.2":        false,
		"ghcr.io/acme/java:0.90.0-jdk21": false,
		"ghcr.io/acme/java@sha256:abcd":  false,
	} {
		_, warnings, err := ParseHarnesses([]byte("harnesses:\n  - {name: java, agent: claude, image: \"" + image + "\"}\n"))
		if err != nil {
			t.Fatalf("%s: %v", image, err)
		}
		if got := len(warnings) == 1 && strings.Contains(warnings[0], "mutable tag"); got != mutable {
			t.Errorf("%s: warnings = %q, want mutable %v", image, warnings, mutable)
		}
	}
	path := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, path, "harnesses:\n  - {name: java, agent: claude, image: \"a:latest\"}\n", 0)
	var l eventLog
	if hs := NewHarnessFile(path, l.log).Entries(); len(hs) != 1 || l.count("harness_registry_warning") != 1 {
		t.Errorf("entries %+v, events %q: a warning does not reject the file", hs, l.events)
	}
}

// startTaskACP starts a task agent under harness on r (given an ACP fake
// launcher) and returns its acp-wrapper argv with the test's temp dirs
// replaced by placeholders, so two runs compare equal.
func startTaskACP(t *testing.T, r *Runner, harness string) ([]string, error) {
	t.Helper()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	wsRoot := t.TempDir()
	acp := &fakeLauncher{}
	r.Workspaces, r.Launcher, r.AcpLauncher, r.SessionsRoot = workspace.NewStub(wsRoot), &fakeLauncher{}, acp, t.TempDir()
	_, err := r.Start(context.Background(), Plan{
		Kind: agent.TaskAgent, Branch: "feat-x", ProjectPath: projectPath,
		TaskPath: filepath.Join(orchDir, "tasks", "first.yaml"), TaskName: "first", Harness: harness,
	})
	repl := strings.NewReplacer(orchDir, "<orch>", wsRoot, "<ws>", r.SessionsRoot, "<sessions>")
	var argv []string
	for i, a := range acp.last.Command {
		// The sandbox name hashes the project path; the lifecycle is per launch.
		if i > 0 && slices.Contains([]string{"--sandbox", "--lifecycle-id", "--lifecycle-start"}, acp.last.Command[i-1]) {
			a = "<varies>"
		}
		argv = append(argv, repl.Replace(a))
	}
	return argv, err
}

// No harnesses file (nil, or a path that does not exist) leaves every launch
// argv as it was.
func TestRegistryNoFileLeavesArgvUnchanged(t *testing.T) {
	for _, harness := range []string{"", task.HarnessDefault, task.HarnessCodex} {
		base, err := startTaskACP(t, &Runner{Kit: "kit-ref", Image: "acp:1"}, harness)
		if err != nil {
			t.Fatal(err)
		}
		withFile, err := startTaskACP(t, &Runner{Kit: "kit-ref", Image: "acp:1", HarnessFile: NewHarnessFile(filepath.Join(t.TempDir(), "harnesses.yaml"), nil)}, harness)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(base, withFile) {
			t.Errorf("harness %q: argv with a missing file\n%q\nwant\n%q", harness, withFile, base)
		}
	}
}

// A harnesses-file entry reaches acp-wrapper as its image, kit and agent.
func TestRegistryFileEntryLaunchArgv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, path, javaHarnesses, 0)
	r := &Runner{Kit: "kit-ref", Image: "acp:1", HarnessFile: NewHarnessFile(path, nil)}
	for _, tc := range []struct{ harness, template, kit, agent string }{
		{"claude-acp-java", "ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21", "", ""},
		{"claude-acp-kit", "ghcr.io/acme/claude-kit:1", "kit-ref", ""},
		{"codex-node", "ghcr.io/acme/codex-acp-node:0.1.0-node24", "", "codex"},
	} {
		argv, err := startTaskACP(t, r, tc.harness)
		if err != nil {
			t.Fatalf("%s: %v", tc.harness, err)
		}
		if got := argValue(argv, "--template"); got != tc.template {
			t.Errorf("%s: --template = %q, want %q", tc.harness, got, tc.template)
		}
		if got := argValue(argv, "--kit"); got != tc.kit {
			t.Errorf("%s: --kit = %q, want %q", tc.harness, got, tc.kit)
		}
		if got := argValue(argv, "--agent"); got != tc.agent {
			t.Errorf("%s: --agent = %q, want %q", tc.harness, got, tc.agent)
		}
	}
	if _, err := startTaskACP(t, r, "claude-acp-ruby"); err == nil || !strings.Contains(err.Error(), "claude-acp-java") {
		t.Errorf("unknown harness err = %v, want the file's names listed", err)
	}
}
