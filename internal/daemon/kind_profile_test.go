package daemon

import (
	"slices"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/task"
)

// TestProfileDoneStatuses pins the reaper's "terminal for its stage" task
// statuses, and that each is a real task status.
func TestProfileDoneStatuses(t *testing.T) {
	want := map[agent.Kind][]string{
		agent.TaskAgent:   {string(task.StatusSuccess), string(task.StatusFailed)},
		agent.CommitAgent: {string(task.StatusCommitted)},
	}
	for _, k := range agent.Kinds() {
		if got := k.Profile().Done; !slices.Equal(got, want[k]) {
			t.Errorf("%s: Done = %v, want %v", k, got, want[k])
		}
	}
}

func TestKindHarness(t *testing.T) {
	p := &project.Project{Harness: "proj"}
	withOwn := &task.Task{Harness: "own"}
	cases := []struct {
		kind agent.Kind
		t    *task.Task
		want string
	}{
		{agent.TaskAgent, withOwn, "own"},
		{agent.TaskAgent, &task.Task{}, "proj"},
		{agent.CommitAgent, withOwn, "own"},
		{agent.PlanningAgent, withOwn, "proj"},
		{agent.WolfAgent, nil, "proj"},
		{agent.ReviewAgent, withOwn, ""},
		{agent.ArchiveAgent, nil, ""},
		{agent.ProjectAgent, nil, ""},
		{agent.WorkingmanAgent, nil, ""},
	}
	for _, c := range cases {
		if got := kindHarness(c.kind, p, c.t); got != c.want {
			t.Errorf("kindHarness(%s) = %q, want %q", c.kind, got, c.want)
		}
	}
}

// TestProfileReloadDefaults pins the built-in reload policies P.2 shipped.
func TestProfileReloadDefaults(t *testing.T) {
	want := map[agent.Kind]prompts.ReloadPolicy{
		agent.WorkingmanAgent:  prompts.ReloadNotify,
		agent.StepUpAgent:      prompts.ReloadNotify,
		agent.ConciergeAgent:   prompts.ReloadNotify,
		agent.GithubIssueAgent: prompts.ReloadNotify,
		agent.SleepyHeadAgent:  prompts.ReloadNotify,
		agent.WolfAgent:        prompts.ReloadPin,
	}
	for _, k := range agent.Kinds() {
		w, ok := want[k]
		if !ok {
			w = prompts.ReloadNextLaunch
		}
		if got := reloadPolicy(prompts.Config{}, k); got != w {
			t.Errorf("reloadPolicy(%s) = %q, want %q", k, got, w)
		}
	}
}
