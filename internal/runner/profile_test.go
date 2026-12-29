package runner

import (
	"slices"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// TestProfileNamesMatchConstants: the singletons' fixed session and sandbox
// names in the kind profiles are the exported constants other packages use.
func TestProfileNamesMatchConstants(t *testing.T) {
	for _, c := range []struct {
		kind             agent.Kind
		session, sandbox string
	}{
		{agent.WorkingmanAgent, WorkingmanAgentSession, WorkingmanAgentSandbox},
		{agent.SleepyHeadAgent, SleepyHeadSession, SleepyHeadSandbox},
		{agent.StepUpAgent, StepUpSession, StepUpSandbox},
		{agent.ConciergeAgent, ConciergeSession, ConciergeSandbox},
		{agent.GithubIssueAgent, GithubIssueSession, GithubIssueSandbox},
	} {
		p := c.kind.Profile()
		if p.Session != c.session || p.Sandbox != c.sandbox {
			t.Errorf("%s: profile session/sandbox = %q/%q, want %q/%q", c.kind, p.Session, p.Sandbox, c.session, c.sandbox)
		}
		if got := ACPSandboxNameFor(c.kind, "", ""); got != c.sandbox {
			t.Errorf("ACPSandboxNameFor(%s) = %q, want %q", c.kind, got, c.sandbox)
		}
	}
	if got := agent.StepUpAgent.Profile().MCP.Servers; !slices.Equal(got, StepUpMCPs) {
		t.Errorf("step-up profile servers = %v, want StepUpMCPs %v", got, StepUpMCPs)
	}
	if got := agent.GithubIssueAgent.Profile().MCP.Servers; !slices.Equal(got, GithubIssueMCPs) {
		t.Errorf("github-issue profile servers = %v, want GithubIssueMCPs %v", got, GithubIssueMCPs)
	}
}

func TestEscalationKinds(t *testing.T) {
	want := []agent.Kind{
		agent.ProjectAgent, agent.PlanningAgent, agent.TaskAgent, agent.WolfAgent,
		agent.CommitAgent, agent.ArchiveAgent, agent.ReviewAgent, agent.ConciergeAgent, agent.MergeAgent,
	}
	if !slices.Equal(EscalationKinds, want) {
		t.Fatalf("EscalationKinds = %v, want %v", EscalationKinds, want)
	}
}

func TestExpandSandboxName(t *testing.T) {
	const pp = "/orch/my_proj/project.yaml"
	for _, c := range []struct {
		pattern, projectPath, task, want string
	}{
		{"{stream}", pp, "", "my-proj"},
		{"{stream}-{task}-commit", pp, "t1", "my-proj-t1-commit"},
		{"{stream}-{task}", pp, "", ""},
		{"{stream}-wolf", "", "", ""},
		{"step-up", "", "", "step-up"},
		{"", pp, "t1", ""},
	} {
		if got := expandSandboxName(c.pattern, c.projectPath, c.task); got != c.want {
			t.Errorf("expandSandboxName(%q, %q, %q) = %q, want %q", c.pattern, c.projectPath, c.task, got, c.want)
		}
	}
}
