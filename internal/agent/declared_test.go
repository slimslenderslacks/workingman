package agent

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const securityReview = `name: security-review
shape: task-gate
description: Review the task's diff for secrets, injection and unsafe deps.
prompt: security-review
harness: claude-acp-scanners
workdir: task-worktree
mcp:
  servers: [post-office]
  dynamic: false
timeout: 15m
extra:
  severity_threshold: medium
`

// The proposal's example file parses into the profile the task-gate shape
// fixes, with the file's own fields on top.
func TestParseDeclaredTaskGate(t *testing.T) {
	p, err := ParseDeclared([]byte(securityReview))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	if p.Name != "security-review" || p.Shape != ShapeTaskGate || p.Template() != "security-review" {
		t.Errorf("name/shape/template = %q/%q/%q", p.Name, p.Shape, p.Template())
	}
	if p.Description == "" || p.DefaultHarness != "claude-acp-scanners" || p.Timeout != 15*time.Minute {
		t.Errorf("description/harness/timeout = %q/%q/%v", p.Description, p.DefaultHarness, p.Timeout)
	}
	if p.Extra["severity_threshold"] != "medium" {
		t.Errorf("extra = %v", p.Extra)
	}
	if !p.IsDeclared() {
		t.Error("IsDeclared false")
	}
	// The shape's fixed parts.
	if p.Workdir != WorkdirTaskWorktree {
		t.Errorf("workdir = %v", p.Workdir)
	}
	if !p.Mounts.Has(MountReadOnlyWorkdir|MountOrchDir|MountWorktreeDeps) || p.Mounts.Has(MountObserve) ||
		p.Mounts.Has(MountWritable) || p.Mounts.Has(MountSourceWorktree) || p.Mounts.Has(MountReadOnly) {
		t.Errorf("mounts = %b", p.Mounts)
	}
	if p.Sandbox != "{stream}-{task}-security-review" {
		t.Errorf("sandbox = %q", p.Sandbox)
	}
	if p.Persistent || p.Interactive || p.Session != "" || !p.RequiresACP {
		t.Errorf("persistent/interactive/session/acp = %v/%v/%q/%v", p.Persistent, p.Interactive, p.Session, p.RequiresACP)
	}
	if p.Signing != SigningNone || p.Harness != HarnessFromTask {
		t.Errorf("signing/harness policy = %v/%v", p.Signing, p.Harness)
	}
	if !slices.Equal(p.MCP.Servers, []string{"post-office"}) || p.MCP.Dynamic || p.MCP.Escalates || p.MCP.RequireOktaGateway {
		t.Errorf("mcp = %+v", p.MCP)
	}
	if !slices.Equal(p.Requires, []string{".GateResultPath"}) {
		t.Errorf("requires = %v", p.Requires)
	}
}

// A project hook runs in the control dir, like planning, with the source
// worktree mounted read-only beside it and a sandbox of its own per project.
func TestParseDeclaredProjectHook(t *testing.T) {
	p, err := ParseDeclared([]byte("name: plan-critic\nshape: project-hook\nprompt: plan-critic\nworkdir: control-dir\ntimeout: 10m\n"))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	if p.Shape != ShapeProjectHook || p.Workdir != WorkdirControlDir || p.Timeout != 10*time.Minute {
		t.Errorf("shape/workdir/timeout = %q/%v/%v", p.Shape, p.Workdir, p.Timeout)
	}
	if !p.Mounts.Has(MountSourceWorktree|MountReadOnlySource) || p.Mounts.Has(MountOrchDir) || p.Mounts.Has(MountObserve) ||
		p.Mounts.Has(MountWritable) || p.Mounts.Has(MountReadOnly) || p.Mounts.Has(MountWorktreeDeps) {
		t.Errorf("mounts = %b", p.Mounts)
	}
	if p.Sandbox != "{stream}-hook-plan-critic" {
		t.Errorf("sandbox = %q", p.Sandbox)
	}
	if p.Persistent || p.Interactive || p.Session != "" || !p.RequiresACP {
		t.Errorf("persistent/interactive/session/acp = %v/%v/%q/%v", p.Persistent, p.Interactive, p.Session, p.RequiresACP)
	}
	if p.Signing != SigningNone || p.Harness != HarnessFromProject {
		t.Errorf("signing/harness policy = %v/%v", p.Signing, p.Harness)
	}
	if !slices.Equal(p.MCP.Servers, DefaultDeclaredMCP) || p.MCP.Dynamic {
		t.Errorf("mcp = %+v", p.MCP)
	}
	if !slices.Equal(p.Requires, []string{".HookResultPath"}) {
		t.Errorf("requires = %v", p.Requires)
	}
}

// A file with no mcp: block gets post-office only, never the daemon's
// default servers; workdir defaults to the shape's.
func TestParseDeclaredDefaults(t *testing.T) {
	p, err := ParseDeclared([]byte("name: lint-gate\nshape: task-gate\nprompt: lint-gate\n"))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	if !slices.Equal(p.MCP.Servers, DefaultDeclaredMCP) || p.Timeout != 0 || p.DefaultHarness != "" || p.Extra != nil {
		t.Errorf("defaults = %+v", p)
	}
	p, err = ParseDeclared([]byte("name: lint-gate\nshape: task-gate\nprompt: lint-gate\nmcp: {servers: []}\n"))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	if len(p.MCP.Servers) != 0 {
		t.Errorf("explicit empty servers = %v", p.MCP.Servers)
	}
}

func TestParseDeclaredRejects(t *testing.T) {
	base := "shape: task-gate\nprompt: gate\n"
	for _, tc := range []struct {
		name, file, want string
	}{
		{"no name", base, "name is required"},
		{"not kebab", "name: Security_Review\n" + base, "kebab-case"},
		{"too long", "name: " + strings.Repeat("a", 41) + "\n" + base, "longer than"},
		{"shadows task", "name: task\n" + base, "shadows a built-in"},
		{"shadows step-up", "name: step-up\n" + base, "shadows a built-in"},
		{"reserved name", "name: operator\n" + base, "reserved"},
		{"suffix commit", "name: pre-commit\n" + base, "reserved sandbox suffix -commit"},
		{"no shape", "name: g\nprompt: g\n", "shape is required"},
		{"unknown shape", "name: g\nshape: helper\nprompt: g\n", "not one of task-gate, project-hook"},
		{"hook workdir", "name: g\nshape: project-hook\nprompt: g\nworkdir: task-worktree\n", "not allowed by shape project-hook"},
		{"hook dynamic", "name: g\nshape: project-hook\nprompt: g\nmcp: {dynamic: true}\n", "dynamic gateway"},
		{"hook github", "name: g\nshape: project-hook\nprompt: g\nmcp: {servers: [github]}\n", "github"},
		{"hook persistent", "name: g\nshape: project-hook\nprompt: g\npersistent: true\n", "--persistent"},
		{"hook observe", "name: g\nshape: project-hook\nprompt: g\nobserve: true\n", "observe mounts"},
		{"workdir", "name: g\n" + base + "workdir: control-dir\n", "not allowed by shape task-gate"},
		{"workdir shared", "name: g\n" + base + "workdir: shared-workspace\n", "not allowed"},
		{"no prompt", "name: g\nshape: task-gate\n", "prompt is required"},
		{"prompt tmpl", "name: g\nshape: task-gate\nprompt: g.tmpl\n", "without .tmpl"},
		{"prompt path", "name: g\nshape: task-gate\nprompt: ../g\n", "kebab-case template name"},
		{"timeout", "name: g\n" + base + "timeout: soon\n", "timeout"},
		{"timeout negative", "name: g\n" + base + "timeout: -1m\n", "must be positive"},
		{"github", "name: g\n" + base + "mcp: {servers: [post-office, github]}\n", "github"},
		{"dynamic", "name: g\n" + base + "mcp: {dynamic: true}\n", "dynamic gateway"},
		{"persistent", "name: g\n" + base + "persistent: true\n", "--persistent"},
		{"mounts", "name: g\n" + base + "mounts: [/x]\n", "extra mounts"},
		{"observe", "name: g\n" + base + "observe: true\n", "observe mounts"},
		{"roots", "name: g\n" + base + "roots: [/r]\n", "orch roots"},
		{"backup", "name: g\n" + base + "backup_root: /b\n", "backup root"},
		{"step-up", "name: g\n" + base + "step_up_dir: /s\n", "step-up dir"},
		{"concierge", "name: g\n" + base + "concierge_dir: /c\n", "concierge dir"},
		{"access", "name: g\n" + base + "access: read-write\n", "write access"},
		{"sandbox", "name: g\n" + base + "sandbox: mine\n", "sandbox name"},
		{"unknown key", "name: g\n" + base + "colour: blue\n", "colour"},
		{"bad yaml", "name: [g\n", "parse"},
	} {
		_, err := ParseDeclared([]byte(tc.file))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to contain %q", tc.name, err, tc.want)
		}
	}
}
