package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
)

// newArmedMergeEnv is a mergeEnv whose merge poll is already armed and has run
// its immediate check, so a later dispatch does not run another one beside the
// manual request under test.
func newArmedMergeEnv(t *testing.T) *mergeEnv {
	t.Helper()
	e := newMergeEnv(t)
	e.d.syncMergePoll(e.projPath, e.loadProject())
	e.d.handlers.Wait()
	return e
}

// requestMergeNow saves the project with merge_now set (as the TUI does) and
// dispatches it, then waits for the manual run to finish.
func (e *mergeEnv) requestMergeNow(edit func(*project.Project)) {
	e.t.Helper()
	e.saveProject(func(p *project.Project) {
		p.MergeNow = true
		if edit != nil {
			edit(p)
		}
	})
	e.d.dispatchProject(e.projPath, e.loadProject())
	e.d.handlers.Wait()
}

// TestMergeNowRunsPollAndClearsFlag: merge_now runs the check at once, launches
// the merge agent for a moved base, clears the flag, records the result and
// audits request and completion.
func TestMergeNowRunsPollAndClearsFlag(t *testing.T) {
	e := newArmedMergeEnv(t)
	e.advance()

	e.requestMergeNow(nil)

	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("merge agent launches = %d, want 1\n%s", n, e.buf.String())
	}
	if e.loadProject().MergeNow {
		t.Errorf("merge_now not cleared")
	}
	st := e.d.mergePollStatus(e.projPath)
	if st.Result != mergeResultLaunched || st.Trigger != mergeTriggerManual || st.LastRun.IsZero() {
		t.Errorf("status = %+v, want a manual %q run", st, mergeResultLaunched)
	}
	log := e.buf.String()
	if i, j := strings.Index(log, "merge_now_requested"), strings.Index(log, "merge_now_done"); i < 0 || j < i {
		t.Errorf("audit lacks merge_now_requested then merge_now_done:\n%s", log)
	}
}

// TestMergeNowUpToDate: nothing moved, so nothing launches and the result says so.
func TestMergeNowUpToDate(t *testing.T) {
	e := newArmedMergeEnv(t)
	e.requestMergeNow(nil)
	if n := e.lch.countKind(agent.MergeAgent); n != 0 {
		t.Fatalf("launched %d times with nothing to merge", n)
	}
	if got := e.d.mergePollStatus(e.projPath).Result; got != mergeResultUpToDate {
		t.Errorf("result = %q, want %q", got, mergeResultUpToDate)
	}
	if !strings.Contains(e.buf.String(), "merge_now_done") {
		t.Errorf("audit missing merge_now_done:\n%s", e.buf.String())
	}
}

// TestMergeNowSkipReasons: the periodic poll's guards turn a request away, the
// flag is cleared anyway, and the reason is recorded and audited.
func TestMergeNowSkipReasons(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name string
		edit func(*project.Project)
		pre  func(*mergeEnv)
		want string
	}{
		{"idle", func(p *project.Project) { p.Status = project.StatusIdle }, nil, "skipped:not_working:idle"},
		{"opted out", func(p *project.Project) { p.MergeUpstream = &off }, nil, "skipped:merge_upstream_disabled"},
		{"planning", nil, func(e *mergeEnv) {
			e.d.planningMu.Lock()
			e.d.planningBusy[e.projPath] = true
			e.d.planningMu.Unlock()
		}, "skipped:planning_in_flight"},
		{"agent in flight", nil, func(e *mergeEnv) {
			e.advance()
			e.d.onMergePoll(e.projPath)
		}, "skipped:merge_agent_in_flight"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newArmedMergeEnv(t)
			if tc.pre != nil {
				tc.pre(e)
			}
			before := e.lch.countKind(agent.MergeAgent)
			e.requestMergeNow(tc.edit)
			if got := e.lch.countKind(agent.MergeAgent); got != before {
				t.Errorf("merge agent launched by a skipped request")
			}
			if e.loadProject().MergeNow {
				t.Errorf("merge_now not cleared")
			}
			st := e.d.mergePollStatus(e.projPath)
			if st.Result != tc.want || st.Trigger != mergeTriggerManual {
				t.Errorf("status = %+v, want result %q", st, tc.want)
			}
			if log := e.buf.String(); !strings.Contains(log, "merge_now_requested") || !strings.Contains(log, "merge_now_skipped") {
				t.Errorf("audit lacks request/skip events:\n%s", log)
			}
		})
	}
}

// TestMergePollStatusScheduled: a scheduled run is recorded too, and the status
// carries the next scheduled run once the poll is armed and the scheduler runs.
func TestMergePollStatusScheduled(t *testing.T) {
	e := newMergeEnv(t)
	e.sched.Start()
	e.d.syncMergePoll(e.projPath, e.loadProject())
	e.d.handlers.Wait()
	st := e.d.mergePollStatus(e.projPath)
	if st.Trigger != mergeTriggerScheduled || st.Result != mergeResultUpToDate {
		t.Errorf("status = %+v, want a scheduled up-to-date run", st)
	}
	if !st.Next.After(time.Now()) {
		t.Errorf("next = %v, want a future time", st.Next)
	}
}
