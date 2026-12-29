package runner

import (
	"slices"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

func TestMCPServersForGrantsPostOfficeToEscalationKinds(t *testing.T) {
	kinds := map[agent.Kind]string{
		agent.ReviewAgent: "review", agent.ArchiveAgent: "archive", agent.ProjectAgent: "project",
		agent.PlanningAgent: "planning", agent.TaskAgent: "task", agent.CommitAgent: "commit", agent.WolfAgent: "wolf",
		agent.ConciergeAgent: "concierge", agent.MergeAgent: "merge",
	}
	r := &Runner{MCPGatewayURL: "http://localhost:3333", MCPGatewayServers: []string{"gmail"}}
	for k, name := range kinds {
		t.Run(name, func(t *testing.T) {
			// default set is kept
			if got := r.MCPServersFor(Plan{Kind: k}); !slices.Equal(got, []string{"gmail", PostOfficeMCP}) {
				t.Errorf("default set: got %v", got)
			}
			// static_mcps replace the default set but keep their own servers
			if got := r.MCPServersFor(Plan{Kind: k, StaticMCPs: []string{"github"}}); !slices.Equal(got, []string{"github", PostOfficeMCP}) {
				t.Errorf("static: got %v", got)
			}
			// not duplicated, and the plan's slice is untouched
			in := []string{"post-office", "github"}
			if got := r.MCPServersFor(Plan{Kind: k, StaticMCPs: in}); !slices.Equal(got, in) {
				t.Errorf("already listed: got %v", got)
			}
		})
	}
}

func TestMCPServersForPostOfficeNoOpWithoutGatewayOrOtherKinds(t *testing.T) {
	none := &Runner{MCPGatewayServers: []string{"gmail"}}
	if got := none.MCPServersFor(Plan{Kind: agent.TaskAgent}); !slices.Equal(got, []string{"gmail"}) {
		t.Errorf("no gateway URL: got %v", got)
	}
	r := &Runner{MCPGatewayURL: "http://localhost:3333"}
	if got := r.MCPServersFor(Plan{Kind: agent.SleepyHeadAgent}); len(got) != 0 {
		t.Errorf("sleepy-head: got %v", got)
	}
	if got := r.MCPServersFor(Plan{Kind: agent.WorkingmanAgent}); !slices.Equal(got, []string{PostOfficeMCP}) {
		t.Errorf("workingman: got %v", got)
	}
	if got := r.MCPServersFor(Plan{Kind: agent.StepUpAgent, StaticMCPs: StepUpMCPs}); !slices.Equal(got, StepUpMCPs) {
		t.Errorf("step-up: got %v", got)
	}
}
