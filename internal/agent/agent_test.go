package agent

import "testing"

// The Kind strings are not cosmetic: prompts.Render looks up its template by
// `kind.String()+".tmpl"`, and the daemon/TUI label sessions with them. A typo
// here silently breaks template lookup, so pin every value.
func TestKindString(t *testing.T) {
	cases := []struct {
		kind Kind
		want string
	}{
		{ProjectAgent, "project"},
		{PlanningAgent, "planning"},
		{TaskAgent, "task"},
		{WolfAgent, "wolf"},
		{CommitAgent, "commit"},
		{ArchiveAgent, "archive"},
		{ReviewAgent, "review"},
		{WorkingmanAgent, "workingman"},
		{SleepyHeadAgent, "sleepy-head"},
		{StepUpAgent, "step-up"},
		{ConciergeAgent, "concierge"},
		{Kind(99), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.kind.String(); got != tc.want {
			t.Errorf("Kind(%d).String() = %q, want %q", int(tc.kind), got, tc.want)
		}
	}
}

// New kinds are appended to the iota block; if someone inserts one in the
// middle, every previously recorded value shifts underneath persisted session
// records. Pin the ordinals.
func TestKindOrdinals(t *testing.T) {
	cases := []struct {
		kind Kind
		want int
	}{
		{ProjectAgent, 0},
		{PlanningAgent, 1},
		{TaskAgent, 2},
		{WolfAgent, 3},
		{CommitAgent, 4},
		{ArchiveAgent, 5},
		{ReviewAgent, 6},
		{WorkingmanAgent, 7},
		{SleepyHeadAgent, 8},
		{StepUpAgent, 9},
		{ConciergeAgent, 10},
		{GithubIssueAgent, 11},
		{MergeAgent, 12},
	}
	for _, tc := range cases {
		if int(tc.kind) != tc.want {
			t.Errorf("%s = %d, want %d", tc.kind, int(tc.kind), tc.want)
		}
	}
}

// ParseKind is the inverse of String() and must round-trip for every kind —
// the daemon recovers a session's Kind from the on-disk string it wrote, so a
// missing case would silently drop that agent kind on restart reconciliation.
func TestParseKindRoundTrip(t *testing.T) {
	for _, k := range []Kind{ProjectAgent, PlanningAgent, TaskAgent, WolfAgent, CommitAgent, ArchiveAgent, ReviewAgent, WorkingmanAgent, SleepyHeadAgent, StepUpAgent, ConciergeAgent, GithubIssueAgent, MergeAgent} {
		got, ok := ParseKind(k.String())
		if !ok || got != k {
			t.Errorf("ParseKind(%q) = (%v, %v), want (%v, true)", k.String(), got, ok, k)
		}
	}
	if _, ok := ParseKind("nonsense"); ok {
		t.Errorf("ParseKind(nonsense) should report ok=false")
	}
}

// Interactive drives the --print flag in runner.DefaultCommandBuilder and the
// ACP-vs-host routing in Runner.Start, so it has to be exact: the wolf is the
// only kind a human drives.
func TestKindInteractive(t *testing.T) {
	cases := []struct {
		kind Kind
		want bool
	}{
		{ProjectAgent, false},
		{PlanningAgent, false},
		{TaskAgent, false},
		{CommitAgent, false},
		{WolfAgent, true},
		// The archive agent no longer waits for a human to approve a .gitignore
		// change — it reports the proposal instead — so it runs autonomously in
		// an ACP sandbox like the commit agent.
		{ArchiveAgent, false},
		// The review agent is autonomous: it runs under ACP with `--print` so it
		// reaches github through its MCP gateway, like planning.
		{ReviewAgent, false},
		{MergeAgent, false},
		// The workingman agent is autonomous-ACP too (no human drives its
		// prompt; questions arrive over channels) — just persistent.
		{WorkingmanAgent, false},
		// The sleepy-head agent asks the user which behind projects to catch up.
		{SleepyHeadAgent, true},
		// The Step-Up agent serves other agents' requests; the daemon, not a
		// human, gives it its turns.
		{StepUpAgent, false},
		// The concierge interviews the user about the sandbox they want.
		{ConciergeAgent, true},
	}
	for _, tc := range cases {
		if got := tc.kind.Interactive(); got != tc.want {
			t.Errorf("%s.Interactive() = %v, want %v", tc.kind, got, tc.want)
		}
	}
}
