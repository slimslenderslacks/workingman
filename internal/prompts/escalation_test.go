package prompts

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// ephemeralKinds are the agents that run unattended and must escalate trouble
// to the human operator through post-office.
var ephemeralKinds = []agent.Kind{
	agent.ReviewAgent,
	agent.ArchiveAgent,
	agent.ProjectAgent,
	agent.PlanningAgent,
	agent.TaskAgent,
	agent.CommitAgent,
	agent.WolfAgent,
	agent.MergeAgent,
}

// interactiveKinds are helper agents a human talks to; they get no snippet.
var interactiveKinds = []agent.Kind{
	agent.WorkingmanAgent,
	agent.SleepyHeadAgent,
	agent.StepUpAgent,
	agent.ConciergeAgent,
	agent.GithubIssueAgent,
}

func escalationText(t *testing.T) string {
	t.Helper()
	out, err := defaultStore.current().execute("escalation", Data{})
	if err != nil {
		t.Fatalf("execute escalation: %v", err)
	}
	return out
}

func TestEphemeralAgentsEscalate(t *testing.T) {
	shared := escalationText(t)
	for _, want := range []string{
		"post-office", "send_notification", "send_request", "human operator",
		"what you were trying to do", "what failed", "what you already tried",
	} {
		if !strings.Contains(shared, want) {
			t.Errorf("shared snippet missing %q:\n%s", want, shared)
		}
	}
	for _, k := range ephemeralKinds {
		out, err := Render(k, Data{ProjectPath: "/ws/project.yaml", Workspace: "/ws"})
		if err != nil {
			t.Fatalf("Render %v: %v", k, err)
		}
		if got := strings.Count(out, shared); got != 1 {
			t.Errorf("%v: shared escalation text appears %d times, want 1", k, got)
		}
	}
}

func TestInteractiveAgentsDoNotEscalate(t *testing.T) {
	for _, k := range interactiveKinds {
		out, err := Render(k, Data{Workspace: "/ws"})
		if err != nil {
			t.Fatalf("Render %v: %v", k, err)
		}
		if strings.Contains(out, "If you cannot finish: escalate through post-office") {
			t.Errorf("%v must not include the escalation snippet", k)
		}
	}
}
