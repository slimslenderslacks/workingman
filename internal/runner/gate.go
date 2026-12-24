package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/task"
)

// GateResultsDir is the dir under a project's orch dir that holds its task
// gates' result files, one subdir per task
// (docs/proposals/agent-extensibility.md M.3).
const GateResultsDir = "gates"

// GateResultPath is where the task gate kind writes its verdict on taskName:
// <orch dir>/gates/<task>/<kind>.yaml, under the orch dir the gate's sandbox
// mounts writable. Empty without a project path.
func GateResultPath(projectPath, taskName, kind string) string {
	if projectPath == "" || taskName == "" || kind == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(projectPath), GateResultsDir, taskName, kind+".yaml")
}

// GateResult is a gate's result file: its verdict on the task, a one-line
// summary and its report. The daemon reads it in the gate's end callback and
// writes the task's gates: entry from it; the gate never writes the task file.
type GateResult struct {
	Result   task.GateResult `yaml:"result"`   // pass | fail | block
	Summary  string          `yaml:"summary"`  // one line
	Findings string          `yaml:"findings"` // the report; capped when recorded
}

// ErrNoGateResult is ReadGateResult's error for a missing result file: the
// gate's session ended without a verdict, which counts as a fail.
var ErrNoGateResult = errors.New("runner: no gate result file")

// ReadGateResult reads and validates the result file at path. A missing file
// is ErrNoGateResult (wrapped); a file that does not parse, or whose result is
// not pass, fail or block, is an error too. Summary is cut to its first line.
func ReadGateResult(path string) (GateResult, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return GateResult{}, fmt.Errorf("%w at %s", ErrNoGateResult, path)
	}
	if err != nil {
		return GateResult{}, err
	}
	var r GateResult
	if err := yaml.Unmarshal(data, &r); err != nil {
		return GateResult{}, fmt.Errorf("runner: gate result %s: %w", path, err)
	}
	r.Result = task.GateResult(strings.ToLower(strings.TrimSpace(string(r.Result))))
	switch r.Result {
	case task.GatePass, task.GateFail, task.GateBlock:
	default:
		return GateResult{}, fmt.Errorf("runner: gate result %s: result %q is not pass, fail or block", path, r.Result)
	}
	r.Summary = strings.TrimSpace(r.Summary)
	if i := strings.IndexByte(r.Summary, '\n'); i >= 0 {
		r.Summary = strings.TrimSpace(r.Summary[:i])
	}
	return r, nil
}

// readOnlyWorkdir marks the first n mounts read-only (ReadOnlySuffix): the
// working dir and the worktree's git dirs of a kind with
// agent.MountReadOnlyWorkdir, a task gate, which reviews the task worktree
// but cannot change it or commit to its branch (K.2). The runner itself still
// writes the .orch handoff into the working dir from the host.
func readOnlyWorkdir(mounts []string, n int) []string {
	for i := 0; i < n && i < len(mounts); i++ {
		if !strings.HasSuffix(mounts[i], ReadOnlySuffix) {
			mounts[i] += ReadOnlySuffix
		}
	}
	return mounts
}

// declaredMCPServers is a declared kind's gateway servers: exactly its kind
// file's (agent.DefaultDeclaredMCP when it has no mcp: block), never the
// daemon's default set, which may route to GitHub (M.4 invariant 1).
func declaredMCPServers(p Plan) ([]string, bool) {
	prof := p.Kind.Profile()
	if !prof.IsDeclared() {
		return nil, false
	}
	return nonBlank(prof.MCP.Servers), true
}

// declaredExtra is the .Extra a declared kind's template reads; nil for a
// built-in.
func declaredExtra(k agent.Kind) map[string]any {
	if prof := k.Profile(); prof.IsDeclared() {
		return prof.Extra
	}
	return nil
}
