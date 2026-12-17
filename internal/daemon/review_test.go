package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/scheduler"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// newReviewDaemon builds a scheduler-backed, runner-less daemon. Like the cron
// stop-condition tests, the PR-loop routing decisions live entirely in the
// dispatch/scheduler path — nothing here launches an agent (launchReviewAgent
// no-ops without a runner) — so these tests need neither a launcher nor Run().
func newReviewDaemon(t *testing.T, root string) (*Daemon, *safeBuf, *scheduler.Scheduler) {
	t.Helper()
	buf := &safeBuf{}
	sched := scheduler.New()
	d, err := newDaemon(t, []string{root}, audit.New(buf), WithScheduler(sched))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d, buf, sched
}

// reviewDispatchDaemon builds a scheduler- AND runner-backed daemon, unlike
// newReviewDaemon: a call into dispatchProject here can be observed all the
// way through to an actual agent launch (via the recordingLauncher), not just
// the routing/scheduling decision.
func reviewDispatchDaemon(t *testing.T) (*Daemon, *recordingLauncher, string) {
	t.Helper()
	root := t.TempDir()
	stubRoot := t.TempDir()
	a := audit.New(&safeBuf{})
	lch := &recordingLauncher{}
	d, err := newDaemon(t, []string{root}, a,
		WithScheduler(scheduler.New()),
		WithRunner(&runner.Runner{
			Workspaces: workspace.NewStub(stubRoot),
			Launcher:   lch,
			Audit:      a,
			Command:    func(agent.Kind, string) []string { return []string{"true"} },
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The stub workspaces are not git repos: stand in a publish that finds
	// every repo already on its remote.
	d.publishFn = func(string, *project.Project) ([]repoPush, error) { return nil, nil }
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		lch.closeAll()
		_ = d.watcher.Close()
	})
	return d, lch, root
}

// TestReviewCommandDispatchesReviewAgentImmediately covers `:review`
// (internal/tui/review.go's requestReview) end to end through dispatchProject:
// it must not just flip a flag and leave the review agent to run whenever the
// #review poll next fires — it launches it in the very same dispatch, whether
// starting the loop fresh (`review: true` on a project not yet watching) or
// kicking one already watching a PR (`review_now: true`).
func TestReviewCommandDispatchesReviewAgentImmediately(t *testing.T) {
	t.Run("starting the loop fresh", func(t *testing.T) {
		d, lch, root := reviewDispatchDaemon(t)
		projectPath := filepath.Join(root, "project.yaml")
		p := &project.Project{
			Description: "x", Branch: "feat/x", Status: project.StatusIdle,
			Repos:  []project.Repo{{Org: "docker", Name: "gateway"}},
			Review: true, // what requestReview writes on an idle, not-yet-watching project
		}
		if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
			t.Fatalf("SaveAs: %v", err)
		}

		d.dispatchProject(projectPath, p)

		// Launched as soon as the (stubbed) pre-review publish is done, not on
		// the next poll.
		eventually(t, "the review agent launch", func() bool { return lch.countKind(agent.ReviewAgent) == 1 })
	})

	t.Run("kicking an already-watching project", func(t *testing.T) {
		d, lch, root := reviewDispatchDaemon(t)
		projectPath := filepath.Join(root, "project.yaml")
		p := &project.Project{
			Description: "x", Branch: "feat/x", Status: project.StatusIdle,
			Repos:        []project.Repo{{Org: "docker", Name: "gateway"}},
			PullRequests: []project.PullRequest{{Repo: "docker/gateway", Number: 1, State: "open"}},
			ReviewNow:    true, // what requestReview writes on an idle, already-watching project
		}
		if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
			t.Fatalf("SaveAs: %v", err)
		}

		d.dispatchProject(projectPath, p)

		// Bypassing the poll's backoff.
		eventually(t, "the review agent launch", func() bool { return lch.countKind(agent.ReviewAgent) == 1 })
		updated, err := project.Load(projectPath)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if updated.ReviewNow {
			t.Error("review_now should be cleared once the kick has been served")
		}
	})
}

// TestTransitionProjectCompleteRoutes covers the entry decision into the
// PR-resolution loop: only an explicit signal — `review: true`, or a
// PullRequests record already stamped by an earlier review cycle — arms the
// #review poll on top of the idle status every case lands on. Everything
// else, repos or no repos, settles at plain idle (WatchingPR false); there is
// no automatic probing for a PR that might exist (a human starts the loop
// with `:review`). Status alone can no longer distinguish the two outcomes —
// see wantPoll and the WatchingPR assertion below.
func TestTransitionProjectCompleteRoutes(t *testing.T) {
	cases := []struct {
		name     string
		p        project.Project
		wantPoll bool
	}{
		{
			name:     "repos alone do not enter the loop",
			p:        project.Project{Description: "x", Branch: "b", Repos: []project.Repo{{Org: "docker", Name: "gateway"}}},
			wantPoll: false,
		},
		{
			name:     "repoless no flag goes idle",
			p:        project.Project{Description: "x", Branch: "b"},
			wantPoll: false,
		},
		{
			name:     "review flag forces loop even repoless",
			p:        project.Project{Description: "x", Branch: "b", Review: true},
			wantPoll: true,
		},
		{
			// A fix cycle returning through here (task work finished, back to
			// AllCommitted) must keep watching the PR it already recorded, even
			// without `review: true` set.
			name: "already-known PR keeps the loop going",
			p: project.Project{
				Description: "x", Branch: "b",
				Repos:        []project.Repo{{Org: "docker", Name: "gateway"}},
				PullRequests: []project.PullRequest{{Repo: "docker/gateway", Number: 1, State: "open"}},
			},
			wantPoll: true,
		},
		{
			// A live recurring cron project commits directly and opens no PR, so
			// it rests idle and re-fires on cron rather than entering the loop.
			name:     "recurring cron with repos goes idle",
			p:        project.Project{Description: "x", Branch: "b", Repos: []project.Repo{{Org: "docker", Name: "gateway"}}, Cron: "0 * * * *", CronMaxRuns: 720, CronRuns: 390},
			wantPoll: false,
		},
		{
			// The flag still opts a recurring project into the loop explicitly.
			name:     "recurring cron with review flag still reviews",
			p:        project.Project{Description: "x", Branch: "b", Repos: []project.Repo{{Org: "docker", Name: "gateway"}}, Cron: "0 * * * *", CronMaxRuns: 720, CronRuns: 390, Review: true},
			wantPoll: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			d, _, sched := newReviewDaemon(t, root)
			projectPath := filepath.Join(root, "project.yaml")

			d.transitionProjectComplete(projectPath, &tc.p)

			got, err := project.Load(projectPath)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.Status != project.StatusIdle {
				t.Errorf("status = %q, want idle", got.Status)
			}
			if got.WatchingPR() != tc.wantPoll {
				t.Errorf("WatchingPR() = %v, want %v", got.WatchingPR(), tc.wantPoll)
			}
			spec := sched.Spec(reviewPollKey(projectPath))
			if tc.wantPoll && spec != reviewPollSpecs[0] {
				t.Errorf("review poll spec = %q, want %q", spec, reviewPollSpecs[0])
			}
			if !tc.wantPoll && spec != "" {
				t.Errorf("review poll registered for a non-review project: %q", spec)
			}
		})
	}
}

// TestReviewPollSelfHeals: a #review firing on a project that has since
// settled at idle-and-not-watching must retire its own schedule rather than
// keep dispatching.
func TestReviewPollSelfHeals(t *testing.T) {
	root := t.TempDir()
	d, _, sched := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")

	// Arm the poll, then move the project to plain idle (e.g. the reconciler
	// concluded the PR was merged, leaving nothing to watch).
	d.ensureReviewPoll(projectPath)
	if sched.Spec(reviewPollKey(projectPath)) != reviewPollSpecs[0] {
		t.Fatalf("precondition: poll should be registered")
	}
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle,
	}, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}

	d.onReviewPoll(projectPath)

	if got := sched.Spec(reviewPollKey(projectPath)); got != "" {
		t.Errorf("poll survived a firing after the project stopped watching: %q", got)
	}
}

// TestAfterReviewSessionCleanResets: a reconciler run that leaves the project
// idle-and-watching (PR clean this cycle) clears the fix-churn counter and
// keeps polling — the loop must not converge toward the runaway guard while
// idle.
func TestAfterReviewSessionCleanResets(t *testing.T) {
	root := t.TempDir()
	d, buf, _ := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle, Review: true,
		Repos: []project.Repo{{Org: "docker", Name: "gateway"}},
	}, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	// Pretend prior cycles churned.
	d.bumpReviewFixCycles(projectPath)
	d.bumpReviewFixCycles(projectPath)

	d.afterReviewSession(projectPath, nil)

	if !strings.Contains(buf.String(), "review_clean") {
		t.Errorf("expected review_clean in audit:\n%s", buf.String())
	}
	// Counter reset: the next bump starts from 1 again.
	if n := d.bumpReviewFixCycles(projectPath); n != 1 {
		t.Errorf("fix-cycle counter = %d after a clean poll, want reset to 0 (bump→1)", n)
	}
}

// TestReviewCrashDoesNotReadAsCleanAndBlocksAfterMax pins the bug the live run
// exposed: a review agent whose process fails (e.g. its sandbox can't be created
// because the github MCP needs auth) leaves the project in reviewing, and must
// NOT be counted as a clean cycle. Instead it is logged as review_error and, once
// the crashes persist, the project is blocked so the user is told the loop is
// stuck rather than it retrying silently forever.
func TestReviewCrashDoesNotReadAsCleanAndBlocksAfterMax(t *testing.T) {
	root := t.TempDir()
	d, buf, _ := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle, Review: true,
		Repos: []project.Repo{{Org: "docker", Name: "gateway"}},
	}, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}

	crash := errors.New("exit status 1")
	for i := 0; i < maxReviewErrors; i++ {
		d.afterReviewSession(projectPath, crash)
	}

	if strings.Contains(buf.String(), "review_clean") {
		t.Errorf("a crashed review agent was misread as clean:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "review_error") {
		t.Errorf("expected review_error in audit:\n%s", buf.String())
	}
	got, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != project.StatusBlocked {
		t.Errorf("status = %q after %d crashes, want blocked", got.Status, maxReviewErrors)
	}
}

// TestReviewPollBacksOffWhenQuietAndResetsOnChange exercises the change-detection
// gate and adaptive backoff together (via the fingerprint seam, so no gh/network
// is needed): an unchanged PR fingerprint steps the poll to a slower cadence
// without launching the agent, and a changed fingerprint snaps it back to the
// fast cadence and reconciles.
func TestReviewPollBacksOffWhenQuietAndResetsOnChange(t *testing.T) {
	root := t.TempDir()
	d, buf, sched := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle,
		Repos:        []project.Repo{{Org: "docker", Name: "gateway"}},
		PullRequests: []project.PullRequest{{Repo: "docker/gateway", Number: 1}},
	}, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}

	// Fingerprint seam: return whatever `fp` currently holds.
	fp := "same"
	d.reviewFingerprintFn = func(string, *project.Project) (string, bool) { return fp, true }

	// Establish the baseline the way a clean reconcile does.
	d.afterReviewSession(projectPath, nil)
	if got, ok := d.lastReviewFinger(projectPath); !ok || got.fp != "same" || got.source != reviewFingerMCP {
		t.Fatalf("baseline = (%+v,%v), want (same/mcp,true)", got, ok)
	}
	d.ensureReviewPoll(projectPath) // arm at base cadence
	if sched.Spec(reviewPollKey(projectPath)) != reviewPollSpecs[0] {
		t.Fatalf("poll should start at the fast cadence")
	}

	// Quiet ticks: fingerprint unchanged → back off one rung each, no agent run.
	for i := 1; i < len(reviewPollSpecs); i++ {
		d.onReviewPoll(projectPath)
		if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[i] {
			t.Fatalf("after quiet tick %d, cadence = %q, want %q", i, got, reviewPollSpecs[i])
		}
	}
	if !strings.Contains(buf.String(), "review_poll_quiet") {
		t.Errorf("expected review_poll_quiet in audit:\n%s", buf.String())
	}
	// Capped: another quiet tick stays at the slowest rung.
	d.onReviewPoll(projectPath)
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[len(reviewPollSpecs)-1] {
		t.Errorf("cadence past cap = %q, want %q", got, reviewPollSpecs[len(reviewPollSpecs)-1])
	}

	// A change snaps back to the fast cadence and fires the agent.
	fp = "changed"
	d.onReviewPoll(projectPath)
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[0] {
		t.Errorf("after change, cadence = %q, want fast %q", got, reviewPollSpecs[0])
	}
	if !strings.Contains(buf.String(), "review_poll_fired") {
		t.Errorf("expected review_poll_fired after a detected change:\n%s", buf.String())
	}
}

// TestReviewNowKickForcesImmediateReconcile pins the `:review` kick on an
// already-reviewing project: a ReviewNow request must clear the flag (so it's
// one-shot and the daemon's own clearing write can't re-fire it), snap a
// backed-off poll cadence back to the fast rung, and skip the fingerprint gate
// so the reconcile happens now instead of at the next (slow) tick.
func TestReviewNowKickForcesImmediateReconcile(t *testing.T) {
	root := t.TempDir()
	d, buf, sched := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle, Review: true,
		Repos:     []project.Repo{{Org: "docker", Name: "gateway"}},
		ReviewNow: true,
	}, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	// Arm the poll and back it all the way off, as a long-quiet PR would be.
	d.ensureReviewPoll(projectPath)
	for i := 1; i < len(reviewPollSpecs); i++ {
		d.growReviewBackoff(projectPath)
	}
	d.rescheduleReviewPoll(projectPath, reviewPollSpecs[len(reviewPollSpecs)-1])

	d.handleProject(projectPath)

	// The one-shot flag is cleared (as the daemon, so it can't retrigger).
	got, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.ReviewNow {
		t.Errorf("ReviewNow still set; the kick must clear it")
	}
	if got.UpdatedBy != project.WriterDaemon {
		t.Errorf("clear written by %q, want daemon (so it doesn't re-fire)", got.UpdatedBy)
	}
	// Cadence snapped back to fast, and the forced reconcile was logged.
	if spec := sched.Spec(reviewPollKey(projectPath)); spec != reviewPollSpecs[0] {
		t.Errorf("poll cadence = %q, want fast %q after a kick", spec, reviewPollSpecs[0])
	}
	if !strings.Contains(buf.String(), "review_poll_forced") {
		t.Errorf("expected review_poll_forced in audit:\n%s", buf.String())
	}
}

// TestReviewPRFingerprintNoPRs pins the fingerprint gate's guards: with no PRs
// to watch (or only entries missing a repo/number) it reports ok=false without
// shelling gh, so onReviewPoll falls through to running the agent rather than
// treating the project as quiet.
func TestReviewPRFingerprintNoPRs(t *testing.T) {
	root := t.TempDir()
	d, _, _ := newReviewDaemon(t, root)
	path := filepath.Join(root, "project.yaml")

	if _, ok := d.reviewPRFingerprint(path, &project.Project{}); ok {
		t.Errorf("fingerprint ok=true with no PRs, want false")
	}
	if _, ok := d.reviewPRFingerprint(path, &project.Project{PullRequests: []project.PullRequest{{}}}); ok {
		t.Errorf("fingerprint ok=true with an unusable PR entry, want false")
	}
}

// TestReviewFixCyclesBlockAfterMax: a PR that keeps generating fix work without
// ever coming back clean must eventually stop and hand off to the wolf, rather
// than churning forever.
func TestReviewFixCyclesBlockAfterMax(t *testing.T) {
	root := t.TempDir()
	d, buf, _ := newReviewDaemon(t, root)
	projectPath := filepath.Join(root, "project.yaml")

	// A ready task keeps dispatchNextTask (reached via revisitProject on the
	// working branch) a no-op under the runner-less daemon while leaving the
	// project in status:working.
	tasksDir := filepath.Join(root, "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := task.Save(filepath.Join(tasksDir, "fix.yaml"), &task.Task{Name: "fix", Status: task.StatusReady}); err != nil {
		t.Fatalf("save task: %v", err)
	}

	writeWorking := func() {
		if err := project.SaveAs(projectPath, &project.Project{
			Description: "x", Branch: "b", Status: project.StatusWorking,
			Repos: []project.Repo{{Org: "docker", Name: "gateway"}},
		}, project.WriterAgent); err != nil {
			t.Fatalf("SaveAs working: %v", err)
		}
	}

	// Each afterReviewSession that finds the project in working counts one fix
	// cycle. Drive maxReviewFixCycles+1 of them; the last exceeds the bound.
	for i := 0; i <= maxReviewFixCycles; i++ {
		writeWorking()
		d.afterReviewSession(projectPath, nil)
	}

	got, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != project.StatusBlocked {
		t.Fatalf("status = %q after %d fix cycles, want blocked", got.Status, maxReviewFixCycles+1)
	}
	if !strings.Contains(buf.String(), "project_blocked") {
		t.Errorf("expected project_blocked in audit:\n%s", buf.String())
	}
	if !strings.Contains(got.BlockedReason, "converging") {
		t.Errorf("blocked_reason = %q, want it to explain the non-convergence", got.BlockedReason)
	}
}

func TestMergedTransition(t *testing.T) {
	run := func(t *testing.T, status project.Status, prs []project.PullRequest, extra []string, probeOK bool) *project.Project {
		root := t.TempDir()
		d, _, _ := newReviewDaemon(t, root)
		d.reposWithCommitsFn = func(string, *project.Project) ([]string, bool) { return extra, probeOK }
		path := filepath.Join(root, "project.yaml")
		if err := project.SaveAs(path, &project.Project{
			Description: "x", Branch: "b", Status: status, Review: true,
			Repos:        []project.Repo{{Org: "docker", Name: "gateway"}},
			PullRequests: prs,
		}, project.WriterAgent); err != nil {
			t.Fatal(err)
		}
		d.afterReviewSession(path, nil)
		got, err := project.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	merged := []project.PullRequest{{Repo: "docker/gateway", Number: 1, State: "merged"}}
	open := []project.PullRequest{{Repo: "docker/gateway", Number: 1, State: "open"}}

	if got := run(t, project.StatusIdle, merged, nil, true); got.Status != project.StatusMerged || got.UpdatedBy != project.WriterDaemon {
		t.Errorf("all merged: status=%q by=%q, want merged by daemon", got.Status, got.UpdatedBy)
	}
	if got := run(t, project.StatusIdle, open, nil, true); got.Status != project.StatusIdle {
		t.Errorf("open PR: status=%q, want idle", got.Status)
	}
	if got := run(t, project.StatusIdle, merged, []string{"docker/other"}, true); got.Status != project.StatusIdle {
		t.Errorf("unreviewed branch with commits: status=%q, want idle", got.Status)
	}
	if got := run(t, project.StatusIdle, merged, nil, false); got.Status != project.StatusIdle {
		t.Errorf("probe failure: status=%q, want idle", got.Status)
	}
	if got := run(t, project.StatusBlocked, merged, nil, true); got.Status != project.StatusBlocked {
		t.Errorf("blocked project must not move to merged, got %q", got.Status)
	}
}

// TestReviewPollSpecsDoubleToHourCap pins the backoff ladder's shape: it starts
// at 2m, doubles each rung, and is capped at ~1h.
func TestReviewPollSpecsDoubleToHourCap(t *testing.T) {
	var prev time.Duration
	for i, spec := range reviewPollSpecs {
		d, err := time.ParseDuration(strings.TrimPrefix(spec, "@every "))
		if err != nil {
			t.Fatalf("spec %q: %v", spec, err)
		}
		switch {
		case i == 0 && d != 2*time.Minute:
			t.Errorf("base rung = %v, want 2m", d)
		case i > 0 && i < len(reviewPollSpecs)-1 && d != 2*prev:
			t.Errorf("rung %d = %v, want double %v", i, d, prev)
		case i == len(reviewPollSpecs)-1 && (d != time.Hour || d <= prev || d > 2*prev):
			t.Errorf("cap rung = %v after %v, want 1h", d, prev)
		}
		prev = d
	}
}

// reviewWatchedProject writes an idle-and-watching project with one PR. fp,
// when non-nil, is the fingerprint the review agent recorded for it.
func reviewWatchedProject(t *testing.T, root string, fp *project.PRFingerprint) (string, *project.Project) {
	t.Helper()
	projectPath := filepath.Join(root, "project.yaml")
	p := &project.Project{
		Description: "x", Branch: "b", Status: project.StatusIdle, Review: true,
		Repos: []project.Repo{{Org: "docker", Name: "gateway"}},
		PullRequests: []project.PullRequest{{
			Repo: "docker/gateway", Number: 1, State: "open", HeadSHA: "abc", Fingerprint: fp,
		}},
	}
	if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	return projectPath, p
}

// TestReviewPollComparesMCPFingerprint: with an MCP baseline, an equal MCP
// fingerprint is quiet (no dispatch, one rung slower) and a different one
// dispatches and snaps the cadence back to fast.
func TestReviewPollComparesMCPFingerprint(t *testing.T) {
	root := t.TempDir()
	d, buf, sched := newReviewDaemon(t, root)
	projectPath, _ := reviewWatchedProject(t, root, nil)
	fp := "one"
	d.reviewFingerprintFn = func(string, *project.Project) (string, bool) { return fp, true }

	d.afterReviewSession(projectPath, nil) // clean reconcile records the baseline
	if b, ok := d.lastReviewFinger(projectPath); !ok || b.fp != "one" || b.source != reviewFingerMCP {
		t.Fatalf("baseline = (%+v,%v), want MCP baseline \"one\"", b, ok)
	}
	d.rescheduleReviewPoll(projectPath, reviewPollSpecs[0])

	buf.Reset()
	d.onReviewPoll(projectPath)
	if strings.Contains(buf.String(), "review_poll_fired") || !strings.Contains(buf.String(), "review_poll_quiet") {
		t.Errorf("unchanged fingerprint should be quiet:\n%s", buf.String())
	}
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[1] {
		t.Errorf("cadence after quiet tick = %q, want %q", got, reviewPollSpecs[1])
	}

	fp = "two"
	buf.Reset()
	d.onReviewPoll(projectPath)
	if !strings.Contains(buf.String(), "review_poll_fired") || !strings.Contains(buf.String(), "reason=changed") {
		t.Errorf("changed fingerprint should dispatch:\n%s", buf.String())
	}
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[0] {
		t.Errorf("cadence after change = %q, want fast %q", got, reviewPollSpecs[0])
	}
}

// TestReviewPollSeedsBaselineFromAgentFingerprint: after a restart (no
// in-memory baseline) the agent-recorded fingerprint in project.yaml is the
// baseline, so an MCP probe showing the PR exactly as the agent last saw it is
// quiet rather than a forced dispatch.
func TestReviewPollSeedsBaselineFromAgentFingerprint(t *testing.T) {
	root := t.TempDir()
	d, buf, sched := newReviewDaemon(t, root)
	recorded := &project.PRFingerprint{LatestCommentID: 7, CheckStates: []project.CheckState{{Name: "ci", State: "success"}}}
	projectPath, p := reviewWatchedProject(t, root, recorded)
	agentFP, ok := agentRecordedFingerprint(p)
	if !ok {
		t.Fatal("precondition: agent fingerprint should be usable")
	}
	mcpFP := agentFP
	d.reviewFingerprintFn = func(string, *project.Project) (string, bool) { return mcpFP, true }
	d.rescheduleReviewPoll(projectPath, reviewPollSpecs[0])

	d.onReviewPoll(projectPath)
	if !strings.Contains(buf.String(), "review_poll_quiet") || !strings.Contains(buf.String(), "baseline=agent") {
		t.Errorf("MCP fingerprint equal to the agent-recorded one should be quiet:\n%s", buf.String())
	}
	if b, ok := d.lastReviewFinger(projectPath); !ok || b.source != reviewFingerAgent {
		t.Errorf("baseline = (%+v,%v), want seeded from agent", b, ok)
	}
	if rp := d.projectLive(projectPath, nil).ReviewPoll; rp == nil || !rp.HasBaseline || rp.BaselineSource != "agent" || rp.BackoffIndex != 1 {
		t.Errorf("snapshot review_poll = %+v, want has_baseline/agent at rung 1", rp)
	}

	// Something new on the PR: the MCP probe no longer matches → dispatch.
	mcpFP = "different"
	buf.Reset()
	d.onReviewPoll(projectPath)
	if !strings.Contains(buf.String(), "reason=changed") {
		t.Errorf("expected a changed dispatch:\n%s", buf.String())
	}
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[0] {
		t.Errorf("cadence = %q, want fast", got)
	}
}

// TestReviewPollUnverifiedFailsOpenWithBackoff: with the MCP check unavailable
// every tick still dispatches the agent (fail open) but the cadence keeps
// backing off to the cap instead of running every 2m; the agent-recorded
// fingerprint becomes the baseline, and a change in it snaps back to fast.
func TestReviewPollUnverifiedFailsOpenWithBackoff(t *testing.T) {
	root := t.TempDir()
	d, buf, sched := newReviewDaemon(t, root)
	projectPath, _ := reviewWatchedProject(t, root, nil)
	d.reviewFingerprintFn = func(string, *project.Project) (string, bool) { return "", false }
	d.ensureReviewPoll(projectPath)

	for i := 1; i <= len(reviewPollSpecs); i++ {
		buf.Reset()
		d.onReviewPoll(projectPath)
		if !strings.Contains(buf.String(), "review_poll_fired") || !strings.Contains(buf.String(), "reason=unverified") {
			t.Fatalf("tick %d: unverified poll must still dispatch:\n%s", i, buf.String())
		}
		want := reviewPollSpecs[min(i, len(reviewPollSpecs)-1)]
		if got := sched.Spec(reviewPollKey(projectPath)); got != want {
			t.Fatalf("tick %d: cadence = %q, want %q", i, got, want)
		}
	}

	// Neither source: the clean reconcile records no baseline, cadence untouched.
	d.afterReviewSession(projectPath, nil)
	if _, ok := d.lastReviewFinger(projectPath); ok {
		t.Errorf("baseline recorded with no fingerprint source")
	}
	if !strings.Contains(buf.String(), "review_baseline_unavailable") {
		t.Errorf("expected review_baseline_unavailable:\n%s", buf.String())
	}
	if rp := d.projectLive(projectPath, nil).ReviewPoll; rp == nil || rp.HasBaseline || rp.BackoffIndex != len(reviewPollSpecs)-1 {
		t.Errorf("snapshot review_poll = %+v, want capped, no baseline", rp)
	}

	// The agent records a fingerprint: it becomes the (first) baseline, which
	// counts as a change → fast cadence.
	record := func(id int64) { reviewWatchedProject(t, root, &project.PRFingerprint{LatestCommentID: id}) }
	record(1)
	d.afterReviewSession(projectPath, nil)
	if b, ok := d.lastReviewFinger(projectPath); !ok || b.source != reviewFingerAgent {
		t.Fatalf("baseline = (%+v,%v), want agent", b, ok)
	}
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[0] {
		t.Errorf("cadence after first agent baseline = %q, want fast", got)
	}

	// Unchanged agent fingerprint after another blind tick: keep backing off.
	d.onReviewPoll(projectPath)
	d.afterReviewSession(projectPath, nil)
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[1] {
		t.Errorf("cadence after unchanged agent fingerprint = %q, want %q", got, reviewPollSpecs[1])
	}

	// The agent saw something new: snap back.
	d.onReviewPoll(projectPath)
	record(2)
	d.afterReviewSession(projectPath, nil)
	if got := sched.Spec(reviewPollKey(projectPath)); got != reviewPollSpecs[0] {
		t.Errorf("cadence after changed agent fingerprint = %q, want fast", got)
	}
	if rp := d.projectLive(projectPath, nil).ReviewPoll; rp == nil || rp.BackoffIndex != 0 || !rp.HasBaseline {
		t.Errorf("snapshot review_poll = %+v, want rung 0 with baseline", rp)
	}
}

// TestRecordReviewBaselinePrefersMCP: when both sources exist the MCP probe
// is the baseline; the agent-recorded fingerprint is only the fallback.
func TestRecordReviewBaselinePrefersMCP(t *testing.T) {
	root := t.TempDir()
	d, _, _ := newReviewDaemon(t, root)
	projectPath, p := reviewWatchedProject(t, root, &project.PRFingerprint{LatestReviewID: 3})
	d.reviewFingerprintFn = func(string, *project.Project) (string, bool) { return "mcp-fp", true }
	d.recordReviewBaseline(projectPath, p)
	if b, ok := d.lastReviewFinger(projectPath); !ok || b.fp != "mcp-fp" || b.source != reviewFingerMCP {
		t.Errorf("baseline = (%+v,%v), want mcp-fp/mcp", b, ok)
	}
}

// TestReviewBackoffGrowCapReset pins the rung arithmetic directly.
func TestReviewBackoffGrowCapReset(t *testing.T) {
	root := t.TempDir()
	d, _, _ := newReviewDaemon(t, root)
	path := filepath.Join(root, "project.yaml")
	for i := 1; i < len(reviewPollSpecs)+3; i++ {
		want := reviewPollSpecs[min(i, len(reviewPollSpecs)-1)]
		if got := d.growReviewBackoff(path); got != want {
			t.Fatalf("grow %d = %q, want %q", i, got, want)
		}
	}
	d.resetReviewBackoff(path)
	if got := d.growReviewBackoff(path); got != reviewPollSpecs[1] {
		t.Errorf("grow after reset = %q, want %q", got, reviewPollSpecs[1])
	}
}

// reviewPublishEnv is a publishEnv — a real git shared workspace whose repos
// push to local bare remotes — with a second daemon that has a scheduler and
// a recording launcher, so a review dispatch can be followed from the
// daemon's pre-review publish to the review agent's launch.
type reviewPublishEnv struct {
	*publishEnv
	rd    *Daemon
	lch   *recordingLauncher
	sched *scheduler.Scheduler
	path  string
}

// newReviewPublishEnv saves an idle, review: true project whose one task is
// committed: the state a daemon restart (or the completion transition) finds
// a watched project in.
func newReviewPublishEnv(t *testing.T) *reviewPublishEnv {
	t.Helper()
	e := &reviewPublishEnv{publishEnv: newPublishEnv(t), lch: &recordingLauncher{}, sched: scheduler.New()}
	a := audit.New(e.buf)
	d, err := newDaemon(t, []string{e.root}, a, WithScheduler(e.sched), WithRunner(&runner.Runner{
		Workspaces: e.stub,
		Launcher:   e.lch,
		Audit:      a,
		Command:    func(agent.Kind, string) []string { return []string{"true"} },
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		e.lch.closeAll()
	})
	e.rd = d
	e.path = filepath.Join(e.root, "project.yaml")
	mustSaveTask(t, filepath.Join(e.tasksDir, "landed.yaml"), &task.Task{Name: "landed", Status: task.StatusCommitted})
	e.p.Description = "x"
	if err := project.SaveAs(e.path, e.p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	return e
}

// load re-reads the project file.
func (e *reviewPublishEnv) load() *project.Project {
	e.t.Helper()
	p, err := project.Load(e.path)
	if err != nil {
		e.t.Fatalf("Load: %v", err)
	}
	return p
}

// waitReviewLaunched waits for the one review agent launch, then for the
// publish's reservation to be released.
func (e *reviewPublishEnv) waitReviewLaunched() {
	e.t.Helper()
	eventually(e.t, "the review agent launch", func() bool { return e.lch.countKind(agent.ReviewAgent) == 1 })
	eventually(e.t, "the publish reservation's release", func() bool { return !e.rd.commitReserved(e.path) })
}

// lastPublish is the snapshot's review_poll.last_publish for the project.
func (e *reviewPublishEnv) lastPublish() []PublishInfo {
	e.t.Helper()
	live := findProject(e.t, e.rd.Snapshot(), filepath.Base(e.root)).Live
	if live == nil || live.ReviewPoll == nil {
		e.t.Fatalf("snapshot has no review_poll: %+v", live)
	}
	return live.ReviewPoll.LastPublish
}

// TestReviewRestartPublishesThenReviews: a daemon restarting onto an
// idle-and-watching project whose committed work was never published (the
// branch is not on the remote at all) publishes it — the review agent's
// launch comes after the push, and finds the branch on the remote — and the
// snapshot shows what was published.
func TestReviewRestartPublishesThenReviews(t *testing.T) {
	e := newReviewPublishEnv(t)
	tip := e.commit("gateway", "landed.txt")

	// What the startup scan does with an idle, watched project.
	e.rd.revisitProject(e.path)
	e.waitReviewLaunched()

	if got := e.remoteTip("gateway"); got != tip {
		t.Fatalf("remote tip = %q, want the committed tip %q published before the review", got, tip)
	}
	log := e.buf.String()
	push, dispatch := strings.Index(log, " push path="), strings.Index(log, " review_dispatch path=")
	if push < 0 || dispatch < 0 || push > dispatch {
		t.Fatalf("want the push audited before review_dispatch (push at %d, dispatch at %d):\n%s", push, dispatch, log)
	}
	wantAll(t, e.auditLines("push")[0], "why=review", "outcome=created", "local="+tip)
	if p := e.load(); p.Status != project.StatusIdle {
		t.Errorf("status = %q, want idle", p.Status)
	}
	pub := e.lastPublish()
	if len(pub) != 1 || pub[0].Repo != "gateway" || pub[0].SHA != tip || pub[0].State != string(hostgit.Created) || pub[0].At.IsZero() {
		t.Errorf("last_publish = %+v, want gateway created at %s", pub, tip)
	}
	var text strings.Builder
	if err := e.rd.Snapshot().WriteText(&text); err != nil {
		t.Fatal(err)
	}
	if want := "published=gateway@" + tip[:12] + "(created "; !strings.Contains(text.String(), want) {
		t.Errorf("text snapshot lacks %q:\n%s", want, text.String())
	}
}

// TestReviewKickPublishesFixFirst: a `:review` kick on a project already
// watching its PR, with a fix committed since the last publish, fast-forwards
// the remote before the review agent runs.
func TestReviewKickPublishesFixFirst(t *testing.T) {
	e := newReviewPublishEnv(t)
	e.commit("gateway", "first.txt")
	e.publishRaw("gateway")
	fix := e.commit("gateway", "fix.txt")
	p := e.load()
	p.PullRequests = []project.PullRequest{{Repo: "docker/gateway", Number: 7, State: "open"}}
	p.ReviewNow = true
	if err := project.SaveAs(e.path, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}

	e.rd.revisitProject(e.path)
	e.waitReviewLaunched()

	if got := e.remoteTip("gateway"); got != fix {
		t.Fatalf("remote tip = %q, want the fix %q published before the review", got, fix)
	}
	if push := e.auditLines("push"); len(push) != 1 {
		t.Fatalf("push entries = %d, want 1:\n%s", len(push), e.buf.String())
	} else {
		wantAll(t, push[0], "why=review", "outcome=fast-forwarded", "local="+fix)
	}
	if pub := e.lastPublish(); len(pub) != 1 || pub[0].State != string(hostgit.FastForwarded) {
		t.Errorf("last_publish = %+v, want gateway fast-forwarded", pub)
	}
}

// TestReviewInSyncDoesNotPush: with every commit already on the remote the
// review agent is launched without a push.
func TestReviewInSyncDoesNotPush(t *testing.T) {
	e := newReviewPublishEnv(t)
	tip := e.commit("gateway", "done.txt")
	e.publishRaw("gateway")

	e.rd.revisitProject(e.path)
	e.waitReviewLaunched()

	if n := len(e.auditLines("push")); n != 0 {
		t.Errorf("push entries = %d for an in-sync branch, want 0:\n%s", n, e.buf.String())
	}
	if c := e.auditLines("publish_check"); len(c) != 1 || !strings.Contains(c[0], "state=in-sync") || !strings.Contains(c[0], "why=review") {
		t.Errorf("publish_check = %v, want one why=review state=in-sync", c)
	}
	if pub := e.lastPublish(); len(pub) != 1 || pub[0].SHA != tip || pub[0].State != string(hostgit.InSync) {
		t.Errorf("last_publish = %+v, want gateway in-sync at %s", pub, tip)
	}
}

// TestReviewPublishFailureBlocks: a publish that cannot land — here the remote
// has a commit the local branch lacks (a reviewer's "Commit suggestion") —
// blocks the project with the precise reason, launches no review agent,
// unregisters the #review poll and clears the review state.
func TestReviewPublishFailureBlocks(t *testing.T) {
	e := newReviewPublishEnv(t)
	e.commit("gateway", "base.txt")
	e.publishRaw("gateway")
	theirs := e.pushTheirs("gateway")
	e.gitID(e.checkout("gateway"), "fetch", "-q", "origin")
	e.rd.reviewMu.Lock()
	e.rd.reviewFixCycles[e.path] = 3
	e.rd.reviewMu.Unlock()

	e.rd.revisitProject(e.path)

	p := waitForProject(t, e.path, 5*time.Second, func(p *project.Project) bool { return p.Status == project.StatusBlocked })
	if !strings.Contains(p.BlockedReason, "is ahead of local") || !strings.Contains(p.BlockedReason, "publishing "+wtBranch+" before the PR review") {
		t.Errorf("blocked_reason = %q, want the precise behind reason", p.BlockedReason)
	}
	eventually(t, "the publish reservation's release", func() bool { return !e.rd.commitReserved(e.path) })
	if n := e.lch.countKind(agent.ReviewAgent); n != 0 {
		t.Errorf("review agent launches = %d, want 0 after a failed publish", n)
	}
	if spec := e.sched.Spec(reviewPollKey(e.path)); spec != "" {
		t.Errorf("review poll still armed (%q) after a failed publish", spec)
	}
	e.rd.reviewMu.Lock()
	cycles := e.rd.reviewFixCycles[e.path]
	e.rd.reviewMu.Unlock()
	if cycles != 0 {
		t.Errorf("review fix cycles = %d, want the review state cleared", cycles)
	}
	if got := e.remoteTip("gateway"); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept", got, theirs)
	}
}

// TestReviewBusyNeitherPublishesNorLaunches: while task or commit work is in
// flight (here, a commit reservation) or a planner runs, a review dispatch
// does nothing at all — no publish, no launch — and a second dispatch while a
// publish is under way is deduplicated the same way.
func TestReviewBusyNeitherPublishesNorLaunches(t *testing.T) {
	cases := []struct {
		name string
		busy func(d *Daemon, path string)
	}{
		{"commit reserved", func(d *Daemon, path string) { d.beginCommit(path, "some-task") }},
		{"planner in flight", func(d *Daemon, path string) { d.beginPlanning(path, nil) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, lch, root := reviewDispatchDaemon(t)
			projectPath := filepath.Join(root, "project.yaml")
			p := &project.Project{
				Description: "x", Branch: "feat/x", Status: project.StatusIdle,
				Repos: []project.Repo{{Org: "docker", Name: "gateway"}}, Review: true,
			}
			if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
				t.Fatal(err)
			}
			var published atomic.Int32
			d.publishFn = func(string, *project.Project) ([]repoPush, error) {
				published.Add(1)
				return nil, nil
			}
			c.busy(d, projectPath)

			d.dispatchReviewAgent(projectPath, p)

			if n := published.Load(); n != 0 {
				t.Errorf("publishes = %d, want 0 on a busy project", n)
			}
			if n := lch.countKind(agent.ReviewAgent); n != 0 {
				t.Errorf("review agent launches = %d, want 0 on a busy project", n)
			}
		})
	}

	t.Run("publish under way", func(t *testing.T) {
		d, lch, root := reviewDispatchDaemon(t)
		projectPath := filepath.Join(root, "project.yaml")
		p := &project.Project{
			Description: "x", Branch: "feat/x", Status: project.StatusIdle,
			Repos: []project.Repo{{Org: "docker", Name: "gateway"}}, Review: true,
		}
		if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
			t.Fatal(err)
		}
		var published atomic.Int32
		hold := make(chan struct{})
		d.publishFn = func(string, *project.Project) ([]repoPush, error) {
			published.Add(1)
			<-hold
			return nil, nil
		}

		d.dispatchReviewAgent(projectPath, p)
		eventually(t, "the first publish", func() bool { return published.Load() == 1 })
		if !d.projectBusy(projectPath) {
			t.Error("project not busy while its pre-review publish runs")
		}
		d.dispatchReviewAgent(projectPath, p)
		close(hold)

		eventually(t, "the review agent launch", func() bool { return lch.countKind(agent.ReviewAgent) == 1 })
		eventually(t, "the publish reservation's release", func() bool { return !d.commitReserved(projectPath) })
		if n := published.Load(); n != 1 {
			t.Errorf("publishes = %d, want 1 (the second dispatch deduplicated)", n)
		}
		if n := lch.countKind(agent.ReviewAgent); n != 1 {
			t.Errorf("review agent launches = %d, want 1", n)
		}
	})
}

// TestReviewFirstPublishOpensPROneCycle: a watched project whose committed
// work has never reached the remote goes from idle-and-watching to its PR
// opening in a single review cycle. The daemon publishes the branch before
// the review agent runs, so the agent finds it on the remote and opens the PR
// at once — no push task, no extra fix cycle, and the poll keeps watching.
func TestReviewFirstPublishOpensPROneCycle(t *testing.T) {
	e := newReviewPublishEnv(t)
	tip := e.commit("gateway", "landed.txt")
	if got := e.remoteTip("gateway"); got != "" {
		t.Fatalf("precondition: branch already on the remote at %q", got)
	}

	e.rd.revisitProject(e.path)
	e.waitReviewLaunched()

	// What the review agent sees: the branch on the remote, at the tip.
	if got := e.remoteTip("gateway"); got != tip {
		t.Fatalf("remote tip = %q at review launch, want %q", got, tip)
	}
	// The agent opens the PR and records it, staying idle and watching.
	p := e.load()
	p.Status = project.StatusIdle
	p.PullRequests = []project.PullRequest{{Repo: "docker/gateway", Number: 1, HeadSHA: tip, State: "open"}}
	if err := project.SaveAs(e.path, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	e.lch.closeKind(t, agent.ReviewAgent)

	eventually(t, "the clean review cycle", func() bool { return strings.Contains(e.buf.String(), "review_clean") })
	if strings.Contains(e.buf.String(), "review_fix_cycle") || strings.Contains(e.buf.String(), "review_push_cycle") {
		t.Errorf("first publish took more than one cycle:\n%s", e.buf.String())
	}
	for _, tk := range loadTasksLenient(e.tasksDir) {
		if tk.IsPushTask() {
			t.Errorf("push task %q written for a first publish", tk.Name)
		}
	}
	if got := e.load(); got.Status != project.StatusIdle || !got.WatchingPR() || len(got.PullRequests) != 1 {
		t.Errorf("project = %s watching=%v prs=%+v, want idle, watching the opened PR", got.Status, got.WatchingPR(), got.PullRequests)
	}
	if spec := e.sched.Spec(reviewPollKey(e.path)); spec == "" {
		t.Error("review poll unregistered after the PR opened")
	}
}

// TestReviewPushOnlyCycleNotCounted: a review session that leaves the project
// working with only push tasks ready (an older prompt, or a hand-written push
// task) is not a fix cycle — it must not walk the project toward the
// maxReviewFixCycles block — while one that also created a fix task is.
func TestReviewPushOnlyCycleNotCounted(t *testing.T) {
	push := func(name string) *task.Task {
		return &task.Task{Name: name, Status: task.StatusReady, DependsOn: []string{"landed"},
			Source: &task.Source{Kind: task.SourceKindPush, Repo: "docker/gateway"}}
	}
	cases := []struct {
		name      string
		ready     []*task.Task
		wantCycle bool
	}{
		{"push only", []*task.Task{push("publish-gateway")}, false},
		{"push and fix", []*task.Task{push("publish-gateway"), {Name: "fix", Status: task.StatusReady,
			Source: &task.Source{Kind: "pr-comment", Ref: "PRRT_1", Repo: "docker/gateway", PR: 1}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			d, buf, _ := newReviewDaemon(t, root)
			projectPath := filepath.Join(root, "project.yaml")
			tasksDir := filepath.Join(root, "tasks")
			if err := os.MkdirAll(tasksDir, 0o755); err != nil {
				t.Fatal(err)
			}
			mustSaveTask(t, filepath.Join(tasksDir, "landed.yaml"), &task.Task{Name: "landed", Status: task.StatusCommitted})
			for _, tk := range tc.ready {
				mustSaveTask(t, filepath.Join(tasksDir, tk.Name+".yaml"), tk)
			}
			if err := project.SaveAs(projectPath, &project.Project{
				Description: "x", Branch: "b", Status: project.StatusWorking,
				Repos:        []project.Repo{{Org: "docker", Name: "gateway"}},
				PullRequests: []project.PullRequest{{Repo: "docker/gateway", Number: 1, State: "open"}},
			}, project.WriterAgent); err != nil {
				t.Fatal(err)
			}
			d.bumpReviewFixCycles(projectPath) // an earlier fix cycle

			d.afterReviewSession(projectPath, nil)

			want := 2 // the earlier cycle is kept either way
			if tc.wantCycle {
				want = 3
			}
			if n := d.bumpReviewFixCycles(projectPath); n != want {
				t.Errorf("fix-cycle counter bumped to %d, want %d", n, want)
			}
			log := buf.String()
			if got := strings.Contains(log, "review_fix_cycle"); got != tc.wantCycle {
				t.Errorf("review_fix_cycle logged = %v, want %v:\n%s", got, tc.wantCycle, log)
			}
			if got := strings.Contains(log, "review_push_cycle"); got == tc.wantCycle {
				t.Errorf("review_push_cycle logged = %v, want %v:\n%s", got, !tc.wantCycle, log)
			}
		})
	}
}
