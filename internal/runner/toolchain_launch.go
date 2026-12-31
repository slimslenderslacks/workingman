package runner

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	switch {
	case !r.DynamicToolchains:
		if m == task.ToolchainDynamic {
			log.Printf("runner: toolchain: WARN task asks for toolchain: dynamic but dynamic toolchains are off (daemon started without --dynamic-toolchains); using the static image")
		}
		return false
	case r.Toolchains == nil:
		log.Printf("runner: toolchain: WARN dynamic toolchains are on but no toolchain builder is configured; using the static image")
		return false
	case m == task.ToolchainStatic:
		log.Printf("runner: toolchain: off for this task (toolchain: static); using the static image")
		return false
	}
	return true
}

// imageTag is the tag of an image reference, for log lines.
func imageTag(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[i+1:]
	}
	return ""
}

// withToolchain returns h with Image replaced by the toolchain image of the
// repos in repoDirs: their toolchain files merged and built (or found in the
// registry) by Toolchains, or the nix base image when no repo has a file. The
// feature is off unless DynamicToolchains and Toolchains are set. Any failure
// (bad file, pin conflict, build, push, timeout) is logged at warn level and h
// returned unchanged, so a launch never does worse than the static image.
//
// Every step is logged with the "runner: toolchain:" prefix: whether dynamic
// toolchains apply, each repo dir read and what it held, the merged package
// list, the digest and key, whether the image was found or built, and the
// image the launch uses.
func (r *Runner) withToolchain(ctx context.Context, h Harness, mode task.ToolchainMode, repoDirs []string) Harness {
	if !r.useToolchain(mode) {
		return h
	}
	name, ok := toolchainHarness(h)
	if !ok {
		log.Printf("runner: toolchain: harness %q takes its own image; using %q", h.Name, h.Image)
		return h
	}
	log.Printf("runner: toolchain: on for harness %s (builder harness %s, mode %q), %d repo dir(s)", h.Name, name, mode, len(repoDirs))
	warn := func(err error) Harness {
		log.Printf("runner: toolchain: WARN harness %s: %v; falling back to image %q", h.Name, err, h.Image)
		return h
	}
	if len(repoDirs) == 0 {
		log.Printf("runner: toolchain: WARN no repo directory to read %s from; the image will be the nix base image", toolchain.FileName)
	}
	var specs []toolchain.Spec
	for _, dir := range repoDirs {
		file := filepath.Join(dir, toolchain.FileName)
		_, statErr := os.Stat(file)
		s, err := toolchain.Load(dir)
		if err != nil {
			return warn(err)
		}
		if statErr != nil {
			log.Printf("runner: toolchain: %s: no %s", dir, toolchain.FileName)
		} else {
			log.Printf("runner: toolchain: %s: found %s: nixpkgs=%q packages=%v", dir, toolchain.FileName, s.Nixpkgs, s.Packages)
		}
		specs = append(specs, s)
	}
	merged, err := toolchain.Merge(specs...)
	if err != nil {
		return warn(err)
	}
	log.Printf("runner: toolchain: merged: nixpkgs=%q packages=%v digest=%s", merged.Nixpkgs, merged.Packages, merged.Digest()[:12])
	timeout := r.ToolchainTimeout
	if timeout <= 0 {
		timeout = toolchain.DefaultBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	res, err := r.Toolchains.Ensure(ctx, name, merged)
	if err != nil {
		return warn(err)
	}
	if strings.TrimSpace(res.Ref) == "" {
		log.Printf("runner: toolchain: WARN builder returned no image for harness %s; keeping %q", h.Name, h.Image)
		return h
	}
	source := "found in the registry"
	if res.Built {
		source = "built and pushed"
	}
	log.Printf("runner: toolchain: key %s (%s) in %s; image %q replaces %q", imageTag(res.Ref), source, time.Since(start).Round(time.Millisecond), res.Ref, h.Image)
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
// else the working directory. The directory of a repo is its workspace
// DirName: plan repos built from a project carry only an Identity, no
// Shortname. A directory that does not exist is logged and left out.
func planRepoDirs(p Plan, workingDir, planningWorktree string) []string {
	root, from := p.TaskWorktree, "task worktree"
	if root == "" {
		root, from = planningWorktree, "planning worktree"
	}
	if root == "" {
		root, from = workingDir, "working dir"
	}
	var out []string
	for _, repo := range p.Repos {
		name := repo.DirName()
		if name == "" || name == "." || name == "/" {
			continue
		}
		dir := filepath.Join(root, name)
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			out = append(out, dir)
		} else {
			log.Printf("runner: toolchain: WARN repo %s: no directory %s in the %s; its %s is not read", repo.Ref(), dir, from, toolchain.FileName)
		}
	}
	return out
}
