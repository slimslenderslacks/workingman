package prompts

import "github.com/slimslenderslacks/work/internal/agent"

// Fixture is one named template input for a kind: a launch shape whose
// branches a template must render (docs/proposals/agent-extensibility.md X.5).
// The tests render them, and [Store] validation executes every kind template
// against every fixture of its kind, so a typo in a branch a single render
// would miss fails the build of the set rather than a launch.
type Fixture struct {
	Name string
	Data Data
}

// Fixtures returns the fixtures of kind, in a fixed order. Each call builds
// fresh values, so a caller may modify what it gets back.
func Fixtures(kind agent.Kind) []Fixture {
	switch kind {
	case agent.ProjectAgent:
		return []Fixture{
			{"default", Data{ProjectPath: "/ws/project.yaml", Workspace: "/ws"}},
		}
	case agent.PlanningAgent:
		return []Fixture{
			{"first-plan", PlanningData(Data{})},
			{"intake", PlanningData(Data{IntakeFiles: []string{"/orch/p/intake/a.md", "/orch/p/intake/b.md"}})},
			{"replan", PlanningData(Data{Replan: true})},
			{"project-changes", PlanningData(Data{ProjectChanges: []string{"description changed"}})},
			{"parallel", PlanningData(Data{MaxParallelTasks: 2})},
			{"parallel-replan", PlanningData(Data{MaxParallelTasks: 2, Replan: true})},
			{"project-harness", ProjectHarnessData()},
			{"no-worktree", Data{Workspace: "/ws", ProjectPath: "/ws/project.yaml", TasksDir: "/ws/tasks"}},
		}
	case agent.TaskAgent:
		retry := WorktreeData()
		retry.Attempt = 1
		resumed := WorktreeData()
		resumed.Resumed = true
		conflict := WorktreeData()
		conflict.Attempt = 1
		conflict.Integration = &IntegrationReport{Result: "conflict", Repo: "gateway", Files: []string{"api/handler.go"}, Landed: []string{"auth"}}
		verify := WorktreeData()
		verify.Attempt = 1
		verify.Integration = &IntegrationReport{Result: "verify_failed", Output: "undefined: Foo"}
		hints := WorktreeData()
		hints.HasTouches = true
		hints.Touches = []string{"gateway/internal/api/**", "gateway/go.mod"}
		hints.Areas = []string{"go-deps"}
		return []Fixture{
			{"first-attempt", WorktreeData()},
			{"retry", retry},
			{"resumed", resumed},
			{"integration-conflict", conflict},
			{"integration-verify", verify},
			{"hints", hints},
			{"legacy", Data{Workspace: "/ws", Branch: "feat/x", TaskPath: "/t.yaml", TaskName: "t"}},
			{"legacy-retry", Data{Workspace: "/ws", Branch: "feat/x", TaskPath: "/t.yaml", TaskName: "t", Attempt: 2}},
		}
	case agent.CommitAgent:
		wt := WorktreeData()
		wt.Workspace = "/ws"
		check := wt
		check.Verify = "go build ./..."
		docs := check
		docs.DocsOnly = true
		return []Fixture{
			{"worktree", wt},
			{"build-check", check},
			{"docs-only", docs},
			{"legacy", Data{Workspace: "/ws", Branch: "feat/x", TaskPath: "/t.yaml"}},
		}
	case agent.WolfAgent:
		host := WolfData()
		sandboxed := WolfData()
		sandboxed.Sandboxed = true
		failed := WolfData()
		failed.FailedTasks = []string{"/ws/tasks/01.yaml", "/ws/tasks/03.yaml"}
		failed.BlockedReason = "task 01 failed"
		resume := WolfData()
		resume.BlockedSessionSummary = "1. Fix the missing import in handler.go\n2. Re-run the task"
		resume.BlockedSessionAttempted = []string{"reverted the last commit", "checked the sandbox logs"}
		resume.SnapshotFile = "/state/snapshot.json"
		inFlight := Data{Workspace: "/orch/p", ProjectPath: "/orch/p/project.yaml", Branch: "feat/x", Worktree: "/ws",
			SnapshotFile: "/home/.workingman/state/snapshot.json",
			InFlightTasks: []InFlightTask{
				{Name: "api", Status: "running"},
				{Name: "docs", Status: "success", QueuePosition: 1, Integrating: true},
				{Name: "ui", Status: "success", QueuePosition: 2},
			}}
		return []Fixture{
			{"host", host},
			{"sandboxed", sandboxed},
			{"failed-tasks", failed},
			{"resume", resume},
			{"in-flight", inFlight},
		}
	case agent.ArchiveAgent:
		return []Fixture{
			{"default", Data{ProjectPath: "/orch/myproj/project.yaml", Workspace: "/ws", TasksDir: "/orch/myproj/tasks", Branch: "feat/x"}},
			{"unintegrated", Data{ProjectPath: "/orch/myproj/project.yaml", Workspace: "/ws", Branch: "feat/x",
				UnintegratedTasks: []UnintegratedTask{
					{Name: "api", Status: "failed", Branch: "wm/feat/x/api", Worktree: "/ws/.worktrees/api", Why: "wm/feat/x/api in gateway is not on feat/x"},
					{Name: "gone", Status: "orphaned", Branch: "wm/feat/x/gone", Why: "wm/feat/x/gone in gateway is not on feat/x"},
				}}},
		}
	case agent.ReviewAgent:
		return []Fixture{
			{"default", Data{Workspace: "/orch/myproj", ProjectPath: "/orch/myproj/project.yaml", ProjectName: "myproj", TasksDir: "/orch/myproj/tasks", Branch: "feat/x"}},
		}
	case agent.WorkingmanAgent:
		return []Fixture{
			{"observing", Data{
				Workspace:    "/home/.workingman/workingman-agent",
				Roots:        []string{"/orch", "/orch2"},
				SnapshotFile: "/home/.workingman/state/snapshot.json",
				AuditLog:     "/orch/logs/audit.log",
				SessionsRoot: "/home/.workingman/sessions",
			}},
			{"no-snapshot", Data{Workspace: "/scratch", Roots: []string{"/orch"}}},
		}
	case agent.SleepyHeadAgent:
		sandboxed := SleepyHeadData()
		sandboxed.Sandboxed = true
		return []Fixture{
			{"behind", SleepyHeadData()},
			{"sandboxed", sandboxed},
			{"nothing-behind", Data{Workspace: "/ws", ReplanInstruction: "x"}},
		}
	case agent.StepUpAgent:
		return []Fixture{
			{"default", Data{
				Workspace:    "/home/.workingman/step-up-agent",
				SnapshotFile: "/home/.workingman/state/snapshot.json",
				SessionsRoot: "/home/.workingman/sessions",
				StepUpDir:    "/home/.workingman/step-up",
			}},
		}
	case agent.ConciergeAgent:
		return []Fixture{
			{"default", ConciergeData()},
			{"no-dir", Data{Workspace: "/ws"}},
		}
	}
	return nil
}

// FixtureData returns the Data of kind's fixture called name, and false when
// kind has no such fixture.
func FixtureData(kind agent.Kind, name string) (Data, bool) {
	for _, f := range Fixtures(kind) {
		if f.Name == name {
			return f.Data, true
		}
	}
	return Data{}, false
}

// SchedulableFixtures are the inputs validation renders schedulable.tmpl with.
func SchedulableFixtures() []SchedulableData {
	return []SchedulableData{{Sandbox: "ix-foo", Concierge: "concierge"}}
}

// PlanningData fills d with the planning paths the planning golden files
// (testdata/planning_*.golden) were captured with.
func PlanningData(d Data) Data {
	d.Workspace = "/orch/p"
	d.ProjectPath = "/orch/p/project.yaml"
	d.ProjectName = "p"
	d.TasksDir = "/orch/p/tasks"
	d.Worktree = "/ws/feat-x"
	d.Repos = []Repo{{DirName: "workingman"}, {DirName: "docs"}}
	d.Harnesses = []HarnessInfo{
		{Name: "claude-acp", Description: "Claude Code in the ACP sandbox image"},
		{Name: "codex-acp", Description: "OpenAI Codex in the codex-acp sandbox image"},
	}
	return d
}

// ProjectHarnessData is a planning launch for a project whose project.yaml
// names a harnesses-file entry, with a second one registered beside it
// (docs/proposals/agent-extensibility.md I.2).
func ProjectHarnessData() Data {
	d := PlanningData(Data{ProjectHarness: "claude-acp-java"})
	d.Harnesses = append(d.Harnesses,
		HarnessInfo{Name: "claude-acp-java", Description: "Claude Code with JDK 21, Maven and Gradle.", Tools: []string{"java", "mvn", "gradle"}},
		HarnessInfo{Name: "claude-acp-node", Tools: []string{"node", "pnpm"}},
	)
	return d
}

// WorktreeData is a first-attempt task that runs in its own task worktree
// (docs/explanation/parallel-task-worktrees.md W2).
func WorktreeData() Data {
	return Data{
		Workspace:    "/ws/.worktrees/api",
		Branch:       "feat/x",
		TaskPath:     "/orch/p/tasks/api.yaml",
		TaskName:     "api",
		TaskWorktree: "/ws/.worktrees/api",
		TaskBranch:   "wm/feat/x/api",
		TaskBase:     []RepoCommit{{Repo: "gateway", Hash: "abc123"}},
	}
}

// WolfData is a host wolf for a blocked project with no prior diagnosis.
func WolfData() Data {
	return Data{ProjectPath: "/ws/project.yaml", Workspace: "/ws", BlockedSessionPath: "/ws/blocked-session.yaml"}
}

// SleepyHeadData has two behind cron projects, one never fired.
func SleepyHeadData() Data {
	return Data{
		Workspace: "/ws",
		BehindProjects: []BehindProject{
			{Name: "nightly", ProjectPath: "/orch/nightly/project.yaml", Cron: "0 2 * * *", LastFired: "2026-11-01 02:00", MissedCount: 5, MostRecent: "2026-11-06 02:00", Status: "idle"},
			{Name: "weekly", ProjectPath: "/orch/weekly/project.yaml", Cron: "0 9 * * 1", MissedCount: 1, MostRecent: "2026-11-02 09:00", Status: "blocked"},
		},
		ReplanInstruction: "run `orch replan <project-path>` once",
	}
}

// ConciergeData is a concierge with its request directory and two roots.
func ConciergeData() Data {
	return Data{
		Workspace:      "/scratch/concierge-agent",
		ConciergeDir:   "/state/concierge",
		ConciergeRoots: []string{"/Users/me/dev", "/Users/me/wsp"},
	}
}
