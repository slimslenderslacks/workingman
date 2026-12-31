package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/toolchain"
)

// captureTimeout bounds the `sbx exec` that lists a sandbox's nix profile.
const captureTimeout = 2 * time.Minute

// ProfileLister lists the nix profile of a sandbox: the JSON of
// `nix profile list --json` run inside it. It is the seam over `sbx exec`,
// so capture is testable with a fake.
type ProfileLister interface {
	ProfileList(ctx context.Context, sandbox string) ([]byte, error)
}

// sbxProfileLister is the production ProfileLister.
type sbxProfileLister struct {
	sbxPath string
	run     sbx.OutputFunc
}

func (l sbxProfileLister) ProfileList(ctx context.Context, sandbox string) ([]byte, error) {
	run := l.run
	if run == nil {
		run = sbx.ExecOutput
	}
	stdout, stderr, err := run(ctx, l.sbxPath, "exec", sandbox, "nix", "profile", "list", "--json")
	if err != nil {
		return nil, fmt.Errorf("sbx exec %s nix profile list: %w: %s", sandbox, err, strings.TrimSpace(string(stderr)))
	}
	return stdout, nil
}

func (r *Runner) profileLister() ProfileLister {
	if r.ProfileLister != nil {
		return r.ProfileLister
	}
	return sbxProfileLister{sbxPath: r.sbxBin()}
}

// CapturesToolchain reports whether the sandbox of task plan p has its nix
// profile captured when the task succeeds: the feature is on and the sandbox
// is a toolchain one (dynamicToolchain). Such a sandbox must outlive the
// agent until the capture has run, so the daemon asks for it to be kept
// (Plan.SaveSandbox) and removes it afterwards (EndToolchainCapture).
func (r *Runner) CapturesToolchain(p Plan) bool {
	return r.dynamicToolchain(p)
}

// CaptureSandboxName is the sandbox a task plan's agent ran in.
func CaptureSandboxName(p Plan) string {
	return SandboxNameFor(agent.TaskAgent, p.ProjectPath, p.TaskName)
}

// EndToolchainCapture removes the sandbox kept for the capture of p's task,
// best-effort.
func (r *Runner) EndToolchainCapture(ctx context.Context, p Plan) {
	name := CaptureSandboxName(p)
	if name == "" {
		return
	}
	if err := r.RemoveSandbox(ctx, name); err != nil {
		log.Printf("runner: toolchain: capture: WARN removing sandbox %s: %v", name, err)
	}
}

// CaptureToolchain records in the toolchain file what the successful task of
// p installed with `nix profile install`: the nixpkgs attributes in the
// sandbox's nix profile that neither the image (the merged toolchain files the
// sandbox was launched with, plus what the image's base profile holds) nor the
// repos' files already list. They are appended with toolchain.AppendPackages
// to the file of the repo the task changed (else the first repo), left
// uncommitted for the commit agent. It returns the packages added and the repo
// directory. Nothing is done unless CapturesToolchain; any failure is logged
// and swallowed (it returns nil), never failing the task.
func (r *Runner) CaptureToolchain(ctx context.Context, p Plan) (added []string, repoDir string) {
	if !r.CapturesToolchain(p) {
		return nil, ""
	}
	sandbox := CaptureSandboxName(p)
	warn := func(format string, args ...any) ([]string, string) {
		log.Printf("runner: toolchain: capture: WARN task %s: %s", p.TaskName, fmt.Sprintf(format, args...))
		return nil, ""
	}
	if sandbox == "" || p.TaskWorktree == "" {
		return warn("no sandbox or task worktree; nothing captured")
	}
	dirs := planRepoDirs(p, "", "")
	if len(dirs) == 0 {
		return warn("no repo directory in %s; nothing captured", p.TaskWorktree)
	}
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	out, err := r.profileLister().ProfileList(ctx, sandbox)
	if err != nil {
		return warn("%v", err)
	}
	installed, err := ParseProfileAttrs(out)
	if err != nil {
		return warn("%v", err)
	}
	// Known: every repo's file now (a superset of the spec the sandbox was
	// launched with, plus anything the agent recorded itself).
	known := map[string]bool{}
	for _, dir := range dirs {
		s, err := toolchain.Load(dir)
		if err != nil {
			return warn("%v", err)
		}
		for _, pkg := range s.Packages {
			known[pkg] = true
		}
	}
	var missing []string
	for _, a := range installed {
		if !known[a] && toolchain.ValidateAttr(a) == nil {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		log.Printf("runner: toolchain: capture: task %s: sandbox %s installed nothing new (%d profile package(s))", p.TaskName, sandbox, len(installed))
		return nil, ""
	}
	repoDir = capturedRepoDir(p, dirs)
	if err := toolchain.AppendPackages(repoDir, missing...); err != nil {
		return warn("append %v to %s: %v", missing, repoDir, err)
	}
	log.Printf("runner: toolchain: capture: task %s: recorded %v in %s/%s", p.TaskName, missing, repoDir, toolchain.FileName)
	return missing, repoDir
}

// ParseProfileAttrs is the nixpkgs attribute names in the JSON of
// `nix profile list --json`, sorted and deduplicated. Entries that did not
// come from nixpkgs (no attrPath under legacyPackages, as with the nix and CA
// bundle the installer puts in the image's profile) are ignored. Both the
// object-of-elements and the older list-of-elements shapes are read.
func ParseProfileAttrs(data []byte) ([]string, error) {
	var doc struct {
		Elements json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("nix profile list: %w", err)
	}
	type element struct {
		AttrPath string `json:"attrPath"`
	}
	var elems []element
	var byName map[string]element
	if err := json.Unmarshal(doc.Elements, &byName); err == nil {
		for _, e := range byName {
			elems = append(elems, e)
		}
	} else if err := json.Unmarshal(doc.Elements, &elems); err != nil {
		return nil, fmt.Errorf("nix profile list: elements: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range elems {
		// legacyPackages.<system>.<attr>
		parts := strings.SplitN(e.AttrPath, ".", 3)
		if len(parts) != 3 || parts[0] != "legacyPackages" || parts[2] == "" || seen[parts[2]] {
			continue
		}
		seen[parts[2]] = true
		out = append(out, parts[2])
	}
	sort.Strings(out)
	return out, nil
}

// capturedRepoDir is the directory among dirs of the repo the task worked in:
// the first with uncommitted changes or a HEAD past the task's base commit,
// else the first.
func capturedRepoDir(p Plan, dirs []string) string {
	base := map[string]string{}
	for _, c := range p.TaskBase {
		base[c.Repo] = c.Hash
	}
	for _, dir := range dirs {
		if repoTouched(dir, base, p) {
			return dir
		}
	}
	return dirs[0]
}

func repoTouched(dir string, base map[string]string, p Plan) bool {
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if git("status", "--porcelain") != "" {
		return true
	}
	head := git("rev-parse", "HEAD")
	for _, repo := range p.Repos {
		if h, ok := base[repo.Ref()]; ok && strings.HasSuffix(dir, "/"+repo.DirName()) {
			return head != "" && head != h
		}
	}
	return false
}
