package runner

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/policy"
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

// useToolchain reports whether a task with toolchain mode m resolves its
// image dynamically. DynamicToolchains is the feature flag: off, every task
// is static (and one asking for dynamic is warned about); on, only an
// explicit static skips resolution.
func (r *Runner) useToolchain(m task.ToolchainMode) bool {
	if !r.DynamicToolchains || r.Toolchains == nil {
		if m == task.ToolchainDynamic {
			log.Printf("runner: toolchain: task asks for toolchain: dynamic but dynamic toolchains are off; using the static image")
		}
		return false
	}
	return m != task.ToolchainStatic
}

// withToolchain returns h with Image replaced by the toolchain image of the
// repos in repoDirs: their toolchain files merged and built (or found in the
// registry) by Toolchains, or the nix base image when no repo has a file. The
// feature is off unless DynamicToolchains and Toolchains are set. Any failure
// (bad file, pin conflict, build, push, timeout) is logged and h returned
// unchanged, so a launch never does worse than the static image.
func (r *Runner) withToolchain(ctx context.Context, h Harness, mode task.ToolchainMode, repoDirs []string) Harness {
	if !r.useToolchain(mode) {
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
	if p.Kind != agent.TaskAgent || !r.DynamicToolchains || r.Toolchains == nil || p.Toolchain == task.ToolchainStatic {
		return false
	}
	h, err := r.resolveHarness(p.Harness)
	if err != nil {
		return false
	}
	_, ok := toolchainHarness(h)
	return ok
}

// commitToolchain reports whether p is a commit agent of a daemon with dynamic
// toolchains on: only then is it told to commit .workingman-toolchain.yaml.
// With the flag off the commit prompt is the one from before the feature.
func (r *Runner) commitToolchain(p Plan) bool {
	return p.Kind == agent.CommitAgent && r.DynamicToolchains && r.Toolchains != nil
}

// toolchainHosts are the hosts `nix profile install` reaches from inside a
// toolchain sandbox: the binary cache, the channel and flake registry, the
// nixpkgs sources and the nix release tarballs.
var toolchainHosts = []string{
	"cache.nixos.org",
	"channels.nixos.org",
	"github.com",
	"releases.nixos.org",
}

// planPolicies are the sbx policy rules p's sandbox gets: the task's own, then,
// for a toolchain sandbox, an allow for each of toolchainHosts so the agent can
// install packages. Any other host an install needs, the agent asks Step-Up for.
func (r *Runner) planPolicies(p Plan) []policy.Rule {
	if !r.dynamicToolchain(p) {
		return p.Policies
	}
	rules := append([]policy.Rule(nil), p.Policies...)
	for _, h := range toolchainHosts {
		rules = append(rules, policy.Rule{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: h})
	}
	return rules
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
