package runner

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/toolchain"
)

// ToolchainBuilder makes sure a toolchain image exists; *toolchain.Builder
// is the production implementation.
type ToolchainBuilder interface {
	Ensure(ctx context.Context, harness string, merged toolchain.Spec) (toolchain.Result, error)
}

// toolchainHarness is the builder's name for a built-in harness, and whether
// the harness takes a toolchain image at all. Harnesses-file entries do not:
// their image is the operator's.
func toolchainHarness(h Harness) (string, bool) {
	switch h.Name {
	case task.HarnessDefault:
		return "claude-code", true
	case task.HarnessCodex:
		return "codex", true
	}
	return "", false
}

// withToolchain returns h with Image replaced by the toolchain image of the
// repos in repoDirs: their toolchain files merged and built (or found in the
// registry) by Toolchains, or the nix base image when no repo has a file. The
// feature is off unless DynamicToolchains and Toolchains are set. Any failure
// (bad file, pin conflict, build, push, timeout) is logged and h returned
// unchanged, so a launch never does worse than the static image.
func (r *Runner) withToolchain(ctx context.Context, h Harness, repoDirs []string) Harness {
	if !r.DynamicToolchains || r.Toolchains == nil {
		return h
	}
	name, ok := toolchainHarness(h)
	if !ok {
		return h
	}
	warn := func(err error) Harness {
		log.Printf("runner: toolchain: harness %s: %v; falling back to image %q", h.Name, err, h.Image)
		return h
	}
	var specs []toolchain.Spec
	for _, dir := range repoDirs {
		s, err := toolchain.Load(dir)
		if err != nil {
			return warn(err)
		}
		specs = append(specs, s)
	}
	merged, err := toolchain.Merge(specs...)
	if err != nil {
		return warn(err)
	}
	timeout := r.ToolchainTimeout
	if timeout <= 0 {
		timeout = toolchain.DefaultBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := r.Toolchains.Ensure(ctx, name, merged)
	if err != nil {
		return warn(err)
	}
	if strings.TrimSpace(res.Ref) == "" {
		return h
	}
	h.Image = res.Ref
	return h
}

// dynamicToolchain reports whether p's sandbox is a toolchain one: the feature
// is on and p's harness is a built-in one, so withToolchain applies to it.
// Only task agents are told, as only they work in the repos.
func (r *Runner) dynamicToolchain(p Plan) bool {
	if !r.DynamicToolchains || r.Toolchains == nil || p.Kind != agent.TaskAgent {
		return false
	}
	h, err := r.resolveHarness(p.Harness)
	if err != nil {
		return false
	}
	_, ok := toolchainHarness(h)
	return ok
}

// planRepoDirs are the directories of the plan's repos in the tree the agent
// works in: the task worktree when there is one, else the planning worktree,
// else the working directory. Only directories that exist are returned.
func planRepoDirs(p Plan, workingDir, planningWorktree string) []string {
	root := p.TaskWorktree
	if root == "" {
		root = planningWorktree
	}
	if root == "" {
		root = workingDir
	}
	var out []string
	for _, repo := range p.Repos {
		if repo.Shortname == "" {
			continue
		}
		dir := filepath.Join(root, repo.Shortname)
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			out = append(out, dir)
		}
	}
	return out
}
