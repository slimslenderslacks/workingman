package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/task"
)

// HookResultsDir is the dir under a project's orch dir that holds its
// project hooks' result files, one subdir per hook point
// (docs/proposals/agent-extensibility.md M.2).
const HookResultsDir = "hooks"

// HookResultPath is where the project hook kind, run at hook point (e.g.
// "after_plan"), writes its verdict: <orch dir>/hooks/<point>/<kind>.yaml.
// Empty when any part is missing.
func HookResultPath(projectPath, point, kind string) string {
	if projectPath == "" || point == "" || kind == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(projectPath), HookResultsDir, point, kind+".yaml")
}

// HookResult is a project hook's result file: its verdict, a one-line
// summary, for an after_plan revise its critique, and for a before_idle fail
// the tasks it asks for. The daemon reads it in the hook's end callback; the
// hook never writes project.yaml, the hook state or a task file.
type HookResult struct {
	Result   string `yaml:"result"`   // after_plan: pass | revise | block; after_integrate, before_idle: pass | fail
	Summary  string `yaml:"summary"`  // one line
	Critique string `yaml:"critique"` // what the planner must change; capped when recorded
	// Tasks, for a before_idle fail, are the new tasks the daemon writes as
	// ready tasks (M.2). At most MaxHookTasks are kept.
	Tasks []HookTask `yaml:"tasks"`
}

// HookTask is one task a before_idle hook's fail asks for: the fields of a
// task file a hook may set. The daemon fills in the rest (status: ready,
// attempts: 0, model: default) and makes the name unique.
type HookTask struct {
	Name        string    `yaml:"name"`
	Description string    `yaml:"description"`
	DependsOn   []string  `yaml:"depends_on"`
	Touches     *[]string `yaml:"touches"`
	Areas       []string  `yaml:"areas"`
}

// MaxHookTasks caps the tasks one before_idle result may add; the rest are
// dropped.
const MaxHookTasks = 20

// Results of a project hook.
const (
	HookPass   = "pass"
	HookRevise = "revise"
	HookBlock  = "block"
	HookFail   = "fail"
)

// AfterPlanResults are the results an after_plan hook may write.
var AfterPlanResults = []string{HookPass, HookRevise, HookBlock}

// AfterIntegrateResults are the results an after_integrate hook may write.
// Either is informational: the task is on the branch already.
var AfterIntegrateResults = []string{HookPass, HookFail}

// BeforeIdleResults are the results a before_idle hook may write.
var BeforeIdleResults = []string{HookPass, HookFail}

// ErrNoHookResult is ReadHookResult's error for a missing result file: the
// hook's session ended without a verdict.
var ErrNoHookResult = errors.New("runner: no hook result file")

// ReadHookResult reads and validates the result file at path: its result
// must be one of allowed. A missing file is ErrNoHookResult (wrapped). The
// summary is cut to its first line, the critique capped like a gate's
// findings (task.CapGateFindings), and the tasks cut to MaxHookTasks.
func ReadHookResult(path string, allowed []string) (HookResult, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return HookResult{}, fmt.Errorf("%w at %s", ErrNoHookResult, path)
	}
	if err != nil {
		return HookResult{}, err
	}
	var r HookResult
	if err := yaml.Unmarshal(data, &r); err != nil {
		return HookResult{}, fmt.Errorf("runner: hook result %s: %w", path, err)
	}
	r.Result = strings.TrimSpace(r.Result)
	if !slices.Contains(allowed, r.Result) {
		return HookResult{}, fmt.Errorf("runner: hook result %s: result %q is not %s", path, r.Result, strings.Join(allowed, ", "))
	}
	r.Summary = strings.TrimSpace(r.Summary)
	if i := strings.IndexByte(r.Summary, '\n'); i >= 0 {
		r.Summary = strings.TrimSpace(r.Summary[:i])
	}
	r.Critique = task.CapGateFindings(strings.TrimSpace(r.Critique))
	if len(r.Tasks) > MaxHookTasks {
		r.Tasks = r.Tasks[:MaxHookTasks]
	}
	return r, nil
}

// readOnlySource marks the source worktree mount read-only (ReadOnlySuffix)
// for a kind with agent.MountReadOnlySource, a project hook, which reads the
// project's source but cannot change it (K.2).
func readOnlySource(worktree string) string {
	if worktree == "" || strings.HasSuffix(worktree, ReadOnlySuffix) {
		return worktree
	}
	return worktree + ReadOnlySuffix
}
