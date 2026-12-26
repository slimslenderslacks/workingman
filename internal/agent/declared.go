package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Shapes of a declared kind (docs/proposals/agent-extensibility.md K.2). A
// shape fixes the dangerous parts of the kind's profile: its working dir,
// mounts, sandbox name and routes. A kind file only picks among them.
const (
	// ShapeTaskGate reviews one task's worktree after the task agent
	// reports success, before the task joins the commit queue (M.3). The
	// worktree is mounted read-only, the orch dir writable for the result
	// file, and the sandbox has no route to github.com.
	ShapeTaskGate = "task-gate"
	// ShapeProjectHook runs at one of a project's lifecycle hook points
	// (pipeline.after_plan, after_integrate, before_idle, M.2) in the
	// project's control dir, like planning, with the source worktree mounted
	// read-only, the control dir writable for the result file, no route to
	// github.com, and its own sandbox per project.
	ShapeProjectHook = "project-hook"
)

// Workdir values of a kind file.
const (
	WorkdirNameTaskWorktree = "task-worktree"
	WorkdirNameControlDir   = "control-dir"
)

// ReservedSuffixes are the sandbox name suffixes of the built-in kinds
// (K.3). A declared kind's sandbox suffix, -{kind}, may not be one. A name
// may not end in -commit either: the commit agent's sandbox is per task like
// a gate's, so gate x-commit on task t would share {stream}-t-x-commit with
// the commit agent of task t-x. The others are per stream ({stream}-review),
// which a per-task name cannot meet within one stream, so security-review is
// a valid name.
var ReservedSuffixes = []string{"-commit", "-wolf", "-review", "-archive", "-project"}

// perTaskSuffix is the reserved suffix of the per-task built-in sandbox.
const perTaskSuffix = "-commit"

// reservedNames are names a declared kind may not take besides the built-in
// kinds': the unknown kind's name and the post-office identities that are not
// kinds.
var reservedNames = []string{"unknown", "operator", "interactive", "daemon"}

// GateResultField is the template field a task gate's prompt must reference:
// where the gate writes its result (M.3).
const GateResultField = ".GateResultPath"

// HookResultField is the template field a project hook's prompt must
// reference: where the hook writes its result (M.2).
const HookResultField = ".HookResultPath"

// DefaultDeclaredMCP are a declared kind's gateway servers when its file has
// no mcp: block. Never the daemon's default set, which may route to GitHub.
var DefaultDeclaredMCP = []string{"post-office"}

// githubMCP is the catalog name of the github MCP server. No declared kind
// may name it: hooks get no github.com route (M.4 invariant 1).
const githubMCP = "github"

// kindNameRE is a kebab-case kind name.
var kindNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// maxKindNameLen bounds a declared kind's name, which ends up in its sandbox
// and session names.
const maxKindNameLen = 40

// declaredDoc is one agents/<name>.yaml.
type declaredDoc struct {
	Name        string         `yaml:"name"`
	Shape       string         `yaml:"shape"`
	Description string         `yaml:"description"`
	Prompt      string         `yaml:"prompt"`
	Harness     string         `yaml:"harness"`
	Workdir     string         `yaml:"workdir"`
	MCP         *declaredMCP   `yaml:"mcp"`
	Timeout     string         `yaml:"timeout"`
	Extra       map[string]any `yaml:"extra"`
}

type declaredMCP struct {
	Servers []string `yaml:"servers"`
	Dynamic bool     `yaml:"dynamic"`
}

// builtinOnly are the keys a kind file may not set, and what each would ask
// for. They stay built-in only (K.2); naming them in the error says why the
// file is refused rather than just "unknown field".
var builtinOnly = map[string]string{
	"persistent":    "--persistent",
	"interactive":   "a human in the loop",
	"session":       "a fixed session name",
	"sandbox":       "a sandbox name (the shape fixes it)",
	"mounts":        "extra mounts",
	"observe":       "the observe mounts (snapshot, audit, sessions)",
	"snapshot":      "the snapshot mount",
	"audit":         "the audit log mount",
	"sessions":      "the sessions mount",
	"roots":         "the orch roots",
	"backup_root":   "the backup root",
	"step_up_dir":   "the step-up dir",
	"concierge_dir": "the concierge dir",
	"access":        "write access (a gate is read-only)",
	"writable":      "writable mounts",
	"routes":        "network routes",
	"network":       "network routes",
}

// ParseDeclared parses and validates one kind file into its profile. It
// checks everything the file alone decides: the name (kebab-case, not a
// built-in's, no reserved suffix), the shape and the workdir it allows, the
// MCP servers, the timeout, and that the file asks for nothing built-in
// only. Unknown keys are errors. Whether the harness and the prompt exist is
// the Registry's check, as it depends on the daemon's other registries.
func ParseDeclared(data []byte) (Profile, error) {
	var keys map[string]yaml.Node
	if err := yaml.Unmarshal(data, &keys); err != nil {
		return Profile{}, fmt.Errorf("parse: %w", err)
	}
	var errs []string
	for _, k := range sortedNodeKeys(keys) {
		if what, ok := builtinOnly[k]; ok {
			errs = append(errs, fmt.Sprintf("%s: a declared kind cannot ask for %s; that stays built-in only", k, what))
		}
	}
	if len(errs) > 0 {
		return Profile{}, errors.New(strings.Join(errs, "; "))
	}
	var doc declaredDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return Profile{}, fmt.Errorf("parse: %w", err)
	}

	name := strings.TrimSpace(doc.Name)
	switch {
	case name == "":
		errs = append(errs, "name is required")
	case !kindNameRE.MatchString(name):
		errs = append(errs, fmt.Sprintf("name %q must be kebab-case", name))
	case len(name) > maxKindNameLen:
		errs = append(errs, fmt.Sprintf("name %q is longer than %d characters", name, maxKindNameLen))
	case isBuiltinName(name):
		errs = append(errs, fmt.Sprintf("name %q shadows a built-in kind", name))
	case slices.Contains(reservedNames, name):
		errs = append(errs, fmt.Sprintf("name %q is reserved", name))
	case slices.Contains(ReservedSuffixes, "-"+name):
		errs = append(errs, fmt.Sprintf("name %q is the reserved sandbox suffix -%s", name, name))
	case strings.HasSuffix(name, perTaskSuffix):
		errs = append(errs, fmt.Sprintf("name %q ends in the reserved sandbox suffix %s", name, perTaskSuffix))
	}

	prompt := strings.TrimSpace(doc.Prompt)
	switch {
	case prompt == "":
		errs = append(errs, "prompt is required")
	case strings.HasSuffix(prompt, ".tmpl"):
		errs = append(errs, fmt.Sprintf("prompt %q is a template name, without .tmpl", prompt))
	case !kindNameRE.MatchString(prompt):
		errs = append(errs, fmt.Sprintf("prompt %q must be a kebab-case template name", prompt))
	}

	harness := strings.TrimSpace(doc.Harness)
	if harness != "" && !kindNameRE.MatchString(harness) {
		errs = append(errs, fmt.Sprintf("harness %q must be a kebab-case harness name", harness))
	}

	var timeout time.Duration
	if t := strings.TrimSpace(doc.Timeout); t != "" {
		d, err := time.ParseDuration(t)
		switch {
		case err != nil:
			errs = append(errs, fmt.Sprintf("timeout %q: %v", t, err))
		case d <= 0:
			errs = append(errs, fmt.Sprintf("timeout %q must be positive", t))
		default:
			timeout = d
		}
	}

	servers := slices.Clone(DefaultDeclaredMCP)
	dynamic := false
	if doc.MCP != nil {
		servers = nil
		for _, s := range doc.MCP.Servers {
			if s = strings.TrimSpace(s); s != "" && !slices.Contains(servers, s) {
				servers = append(servers, s)
			}
		}
		dynamic = doc.MCP.Dynamic
	}
	if slices.Contains(servers, githubMCP) {
		errs = append(errs, "mcp.servers: a declared kind has no github.com route, so it cannot name the github server")
	}

	shape := strings.TrimSpace(doc.Shape)
	workdir := strings.TrimSpace(doc.Workdir)
	var p Profile
	switch shape {
	case "":
		errs = append(errs, fmt.Sprintf("shape is required (%s or %s)", ShapeTaskGate, ShapeProjectHook))
	case ShapeTaskGate:
		if workdir != "" && workdir != WorkdirNameTaskWorktree {
			errs = append(errs, fmt.Sprintf("workdir %q is not allowed by shape %s (allowed: %s)", workdir, shape, WorkdirNameTaskWorktree))
		}
		if dynamic {
			// mcp-add could attach the github server mid-session.
			errs = append(errs, "mcp.dynamic: a task-gate has no github.com route, and a dynamic gateway could add one")
		}
		p = taskGateProfile(name)
	case ShapeProjectHook:
		if workdir != "" && workdir != WorkdirNameControlDir {
			errs = append(errs, fmt.Sprintf("workdir %q is not allowed by shape %s (allowed: %s)", workdir, shape, WorkdirNameControlDir))
		}
		if dynamic {
			errs = append(errs, "mcp.dynamic: a project-hook has no github.com route, and a dynamic gateway could add one")
		}
		p = projectHookProfile(name)
	default:
		errs = append(errs, fmt.Sprintf("shape %q is not one of %s, %s", shape, ShapeTaskGate, ShapeProjectHook))
	}
	if len(errs) > 0 {
		return Profile{}, errors.New(strings.Join(errs, "; "))
	}
	p.Description = strings.TrimSpace(doc.Description)
	p.Prompt = prompt
	p.DefaultHarness = harness
	p.Timeout = timeout
	p.MCP.Servers = servers
	p.MCP.Dynamic = dynamic
	p.Extra = doc.Extra
	return p, nil
}

// taskGateProfile is the profile the task-gate shape fixes: the task
// worktree (and its git dirs) mounted read-only, the orch dir writable for
// the result file, its own sandbox per task, ACP only, not persistent, no
// signing (it cannot commit), and the harness precedence of the task it
// reviews with the kind's harness: below it (I.2).
func taskGateProfile(name string) Profile {
	return Profile{
		Name:        name,
		Shape:       ShapeTaskGate,
		RequiresACP: true,
		Workdir:     WorkdirTaskWorktree,
		Mounts:      MountWorktreeDeps | MountOrchDir | MountReadOnlyWorkdir,
		Sandbox:     "{stream}-{task}-" + name,
		Signing:     SigningNone,
		Harness:     HarnessFromTask,
		Requires:    []string{GateResultField},
	}
}

// projectHookPrefix starts a project hook's sandbox suffix:
// {stream}-hook-{kind}, so a hook's sandbox never takes a built-in's
// per-stream name.
const projectHookPrefix = "-hook-"

// projectHookProfile is the profile the project-hook shape fixes: the
// control dir as its working dir (writable, for the result file), the
// project's source worktree mounted read-only beside it, its own sandbox per
// project, ACP only, not persistent, no signing (it cannot commit), and the
// project's harness with the kind's harness: below it (I.2).
func projectHookProfile(name string) Profile {
	return Profile{
		Name:        name,
		Shape:       ShapeProjectHook,
		RequiresACP: true,
		Workdir:     WorkdirControlDir,
		Mounts:      MountSourceWorktree | MountReadOnlySource,
		Sandbox:     "{stream}" + projectHookPrefix + name,
		Signing:     SigningNone,
		Harness:     HarnessFromProject,
		Requires:    []string{HookResultField},
	}
}

func isBuiltinName(name string) bool {
	for _, k := range Kinds() {
		if k.String() == name {
			return true
		}
	}
	return false
}

func sortedNodeKeys(m map[string]yaml.Node) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
