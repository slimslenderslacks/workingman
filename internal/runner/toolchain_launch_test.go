package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/toolchain"
	"github.com/slimslenderslacks/work/internal/workspace"
)

type fakeToolchainBuilder struct {
	harness string
	spec    toolchain.Spec
	calls   int
	err     error
}

func (f *fakeToolchainBuilder) Ensure(_ context.Context, harness string, merged toolchain.Spec) (toolchain.Result, error) {
	f.calls++
	f.harness, f.spec = harness, merged
	if f.err != nil {
		return toolchain.Result{}, f.err
	}
	return toolchain.Result{Ref: "reg/img:" + harness + "-" + merged.Digest()[:8], Built: true}, nil
}

func tcRepo(t *testing.T, root, name, file string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if file != "" {
		if err := os.WriteFile(filepath.Join(dir, toolchain.FileName), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func tcRunner(b ToolchainBuilder, on bool) *Runner {
	return &Runner{Image: "static/claude:1", CodexImage: "static/codex:1", Toolchains: b, DynamicToolchains: on}
}

func TestWithToolchain(t *testing.T) {
	ctx := context.Background()
	claude := Harness{Name: task.HarnessDefault, Agent: AgentClaude, Image: "static/claude:1"}

	t.Run("single repo", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23]\n")
		fb := &fakeToolchainBuilder{}
		h := tcRunner(fb, true).withToolchain(ctx, claude, task.ToolchainDefault, []string{a})
		if fb.harness != "claude-code" || !reflect.DeepEqual(fb.spec.Packages, []string{"go_1_23"}) {
			t.Fatalf("Ensure(%q, %+v)", fb.harness, fb.spec)
		}
		if h.Image == claude.Image || h.Image == "" {
			t.Fatalf("image not replaced: %q", h.Image)
		}
		if h.Template() != h.Image {
			t.Fatalf("template %q != image %q", h.Template(), h.Image)
		}
	})

	t.Run("multi repo union", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23, ripgrep]\n")
		b := tcRepo(t, root, "b", "packages: [nodejs_22, ripgrep]\n")
		c := tcRepo(t, root, "c", "")
		fb := &fakeToolchainBuilder{}
		codex := Harness{Name: task.HarnessCodex, Agent: AgentCodex, Image: "static/codex:1"}
		h := tcRunner(fb, true).withToolchain(ctx, codex, task.ToolchainDefault, []string{a, b, c})
		if fb.harness != "codex" || !reflect.DeepEqual(fb.spec.Packages, []string{"go_1_23", "nodejs_22", "ripgrep"}) {
			t.Fatalf("Ensure(%q, %+v)", fb.harness, fb.spec)
		}
		if h.Image == codex.Image {
			t.Fatal("image not replaced")
		}
	})

	t.Run("no file is base", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "")
		fb := &fakeToolchainBuilder{}
		h := tcRunner(fb, true).withToolchain(ctx, claude, task.ToolchainDefault, []string{a})
		if fb.calls != 1 || len(fb.spec.Packages) != 0 || fb.spec.Nixpkgs != "" {
			t.Fatalf("want one Ensure with the empty spec, got %d %+v", fb.calls, fb.spec)
		}
		if h.Image == claude.Image {
			t.Fatal("base image not used")
		}
	})

	t.Run("build failure falls back", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23]\n")
		fb := &fakeToolchainBuilder{err: &toolchain.BuildError{Kind: toolchain.KindBuild, Err: errors.New("boom")}}
		if h := tcRunner(fb, true).withToolchain(ctx, claude, task.ToolchainDefault, []string{a}); !reflect.DeepEqual(h, claude) {
			t.Fatalf("got %+v, want unchanged", h)
		}
	})

	t.Run("invalid file or pin conflict falls back", func(t *testing.T) {
		root := t.TempDir()
		bad := tcRepo(t, root, "bad", "packages: ['a b']\n")
		p1 := tcRepo(t, root, "p1", "nixpkgs: nixos-24.11\n")
		p2 := tcRepo(t, root, "p2", "nixpkgs: nixos-25.05\n")
		fb := &fakeToolchainBuilder{}
		r := tcRunner(fb, true)
		for _, dirs := range [][]string{{bad}, {p1, p2}} {
			if h := r.withToolchain(ctx, claude, task.ToolchainDefault, dirs); !reflect.DeepEqual(h, claude) {
				t.Fatalf("%v: got %+v, want unchanged", dirs, h)
			}
		}
		if fb.calls != 0 {
			t.Fatalf("Ensure called %d times", fb.calls)
		}
	})

	t.Run("gate off is unchanged", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23]\n")
		fb := &fakeToolchainBuilder{}
		if h := tcRunner(fb, false).withToolchain(ctx, claude, task.ToolchainDefault, []string{a}); !reflect.DeepEqual(h, claude) || fb.calls != 0 {
			t.Fatalf("got %+v, %d calls", h, fb.calls)
		}
	})

	t.Run("custom harness unchanged", func(t *testing.T) {
		fb := &fakeToolchainBuilder{}
		custom := Harness{Name: "mine", Agent: AgentClaude, Image: "x/y:1"}
		if h := tcRunner(fb, true).withToolchain(ctx, custom, task.ToolchainDefault, nil); !reflect.DeepEqual(h, custom) || fb.calls != 0 {
			t.Fatalf("got %+v, %d calls", h, fb.calls)
		}
	})
}

func TestPlanRepoDirs(t *testing.T) {
	root := t.TempDir()
	a := tcRepo(t, root, "a", "")
	tcRepo(t, root, "other", "")
	p := Plan{TaskWorktree: root, Repos: []workspace.Repo{{Shortname: "a"}, {Shortname: "missing"}}}
	if got := planRepoDirs(p, "/nowhere", ""); !reflect.DeepEqual(got, []string{a}) {
		t.Fatalf("got %v", got)
	}
}

func TestDynamicToolchainPrompt(t *testing.T) {
	p := Plan{Kind: agent.TaskAgent}
	r := tcRunner(&fakeToolchainBuilder{}, false)
	if r.dynamicToolchain(p) {
		t.Error("feature off: want false")
	}
	r = tcRunner(&fakeToolchainBuilder{}, true)
	if !r.dynamicToolchain(p) {
		t.Error("feature on, built-in harness: want true")
	}
	if r.dynamicToolchain(Plan{Kind: agent.PlanningAgent}) {
		t.Error("only task agents are told")
	}
	r.Toolchains = nil
	if r.dynamicToolchain(p) {
		t.Error("no builder: want false")
	}
}

func TestWithToolchainMode(t *testing.T) {
	ctx := context.Background()
	claude := Harness{Name: task.HarnessDefault, Agent: AgentClaude, Image: "static/claude:1"}
	root := t.TempDir()
	a := tcRepo(t, root, "a", "packages: [go_1_23]\n")

	cases := []struct {
		name      string
		on        bool
		mode      task.ToolchainMode
		err       error
		wantCalls int
		wantStat  bool // image stays the static one
	}{
		{"flag off, dynamic request", false, task.ToolchainDynamic, nil, 0, true},
		{"flag off, empty", false, task.ToolchainDefault, nil, 0, true},
		{"flag on, static", true, task.ToolchainStatic, nil, 0, true},
		{"flag on, dynamic", true, task.ToolchainDynamic, nil, 1, false},
		{"flag on, empty", true, task.ToolchainDefault, nil, 1, false},
		{"flag on, dynamic, failure falls back", true, task.ToolchainDynamic, errors.New("boom"), 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb := &fakeToolchainBuilder{err: c.err}
			h := tcRunner(fb, c.on).withToolchain(ctx, claude, c.mode, []string{a})
			if fb.calls != c.wantCalls {
				t.Fatalf("resolver calls = %d, want %d", fb.calls, c.wantCalls)
			}
			if got := h.Image == claude.Image; got != c.wantStat {
				t.Fatalf("image = %q, static = %v, want static = %v", h.Image, got, c.wantStat)
			}
		})
	}
}

func TestDynamicToolchainStaticTask(t *testing.T) {
	r := tcRunner(&fakeToolchainBuilder{}, true)
	p := Plan{Kind: agent.TaskAgent, Toolchain: task.ToolchainStatic}
	if r.dynamicToolchain(p) {
		t.Fatal("a static task is not a toolchain sandbox")
	}
	p.Toolchain = task.ToolchainDynamic
	if !r.dynamicToolchain(p) {
		t.Fatal("a dynamic task is a toolchain sandbox")
	}
}

func TestPlanPoliciesAllowsNixHosts(t *testing.T) {
	own := policy.Rule{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "proxy.golang.org"}
	p := Plan{Kind: agent.TaskAgent, Policies: []policy.Rule{own}}

	if got := tcRunner(&fakeToolchainBuilder{}, false).planPolicies(p); !reflect.DeepEqual(got, p.Policies) {
		t.Errorf("feature off: got %v, want the task's own rules", got)
	}
	static := p
	static.Toolchain = task.ToolchainStatic
	if got := tcRunner(&fakeToolchainBuilder{}, true).planPolicies(static); !reflect.DeepEqual(got, p.Policies) {
		t.Errorf("static task: got %v, want the task's own rules", got)
	}

	got := tcRunner(&fakeToolchainBuilder{}, true).planPolicies(p)
	if len(got) != 1+len(toolchainHosts) || got[0] != own {
		t.Fatalf("got %v, want own rule then one allow per host", got)
	}
	for i, h := range toolchainHosts {
		want := policy.Rule{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: h}
		if got[1+i] != want {
			t.Errorf("rule %d = %v, want %v", 1+i, got[1+i], want)
		}
	}
	if len(p.Policies) != 1 {
		t.Error("planPolicies modified the plan's policies")
	}
}

// Flag off, no agent kind is told about toolchains; the commit agent is only
// when the flag is on.
func TestPromptDataToolchainFlag(t *testing.T) {
	for _, kind := range []agent.Kind{agent.TaskAgent, agent.CommitAgent} {
		off := tcRunner(&fakeToolchainBuilder{}, false).PromptData(Plan{Kind: kind}, t.TempDir(), "")
		if off.DynamicToolchain {
			t.Errorf("%v: flag off: DynamicToolchain set", kind)
		}
		on := tcRunner(&fakeToolchainBuilder{}, true).PromptData(Plan{Kind: kind}, t.TempDir(), "")
		if !on.DynamicToolchain {
			t.Errorf("%v: flag on: DynamicToolchain not set", kind)
		}
	}
	if tcRunner(&fakeToolchainBuilder{}, true).PromptData(Plan{Kind: agent.PlanningAgent}, t.TempDir(), "").DynamicToolchain {
		t.Error("planning agent must not be told")
	}
}
