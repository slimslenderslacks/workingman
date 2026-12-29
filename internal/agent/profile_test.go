package agent

import (
	"slices"
	"testing"
)

func TestProfileNamesRoundTrip(t *testing.T) {
	want := []string{"project", "planning", "task", "wolf", "commit", "archive", "review", "workingman", "sleepy-head", "step-up", "concierge", "github-issue", "merge"}
	var got []string
	for _, k := range Kinds() {
		got = append(got, k.String())
		if back, ok := ParseKind(k.String()); !ok || back != k {
			t.Errorf("ParseKind(%q) = %v, %v; want %v", k, back, ok, k)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	if got := Kind(len(want)).String(); got != "unknown" {
		t.Errorf("out-of-range kind = %q, want unknown", got)
	}
	for _, s := range []string{"", "unknown", "Task"} {
		if _, ok := ParseKind(s); ok {
			t.Errorf("ParseKind(%q) ok, want false", s)
		}
	}
}

// TestProfileTable pins the per-kind sets the profile table replaced.
func TestProfileTable(t *testing.T) {
	kindsWhere := func(f func(Profile) bool) []Kind {
		var out []Kind
		for _, k := range Kinds() {
			if f(k.Profile()) {
				out = append(out, k)
			}
		}
		return out
	}
	cases := []struct {
		name string
		f    func(Profile) bool
		want []Kind
	}{
		{"interactive", func(p Profile) bool { return p.Interactive }, []Kind{WolfAgent, SleepyHeadAgent, ConciergeAgent}},
		{"persistent", func(p Profile) bool { return p.Persistent }, []Kind{WolfAgent, WorkingmanAgent, SleepyHeadAgent, StepUpAgent, ConciergeAgent, GithubIssueAgent}},
		{"requires ACP", func(p Profile) bool { return p.RequiresACP }, []Kind{WorkingmanAgent, StepUpAgent, ConciergeAgent, GithubIssueAgent}},
		{"scratch", func(p Profile) bool { return p.Workdir == WorkdirScratch }, []Kind{WorkingmanAgent, SleepyHeadAgent, StepUpAgent, ConciergeAgent, GithubIssueAgent}},
		{"dynamic", func(p Profile) bool { return p.MCP.Dynamic }, []Kind{TaskAgent, WolfAgent, WorkingmanAgent, ConciergeAgent}},
		{"dynamic fallback", func(p Profile) bool { return p.MCP.DynamicFallback }, []Kind{WorkingmanAgent, ConciergeAgent}},
		{"escalates", func(p Profile) bool { return p.MCP.Escalates }, []Kind{ProjectAgent, PlanningAgent, TaskAgent, WolfAgent, CommitAgent, ArchiveAgent, ReviewAgent, ConciergeAgent, MergeAgent}},
		{"post-office", func(p Profile) bool { return p.MCP.PostOffice }, []Kind{ProjectAgent, PlanningAgent, TaskAgent, WolfAgent, CommitAgent, ArchiveAgent, ReviewAgent, WorkingmanAgent, ConciergeAgent, GithubIssueAgent, MergeAgent}},
		{"okta-gateway", func(p Profile) bool { return p.MCP.RequireOktaGateway }, []Kind{WorkingmanAgent, StepUpAgent, GithubIssueAgent}},
		{"unblock grace", func(p Profile) bool { return p.EndOn.UnblockGrace }, []Kind{WolfAgent}},
		{"always on", func(p Profile) bool { return p.EndOn.AlwaysOn }, []Kind{WorkingmanAgent, StepUpAgent, GithubIssueAgent}},
		{"signs", func(p Profile) bool { return p.Signing != SigningNone }, []Kind{PlanningAgent, TaskAgent, WolfAgent, CommitAgent, ArchiveAgent}},
		{"harness from task", func(p Profile) bool { return p.Harness == HarnessFromTask }, []Kind{TaskAgent, CommitAgent}},
		{"harness from project", func(p Profile) bool { return p.Harness == HarnessFromProject }, []Kind{PlanningAgent, WolfAgent}},
	}
	for _, c := range cases {
		if got := kindsWhere(c.f); !slices.Equal(got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
	// Every non-persistent kind's reload policy is next-launch (empty).
	for _, k := range Kinds() {
		if p := k.Profile(); !p.Persistent && p.Reload != "" {
			t.Errorf("%s: ephemeral kind has reload policy %q", k, p.Reload)
		}
	}
}
