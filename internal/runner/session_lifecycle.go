package runner

import (
	"context"
	"os"
	"time"

	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// The `sandbox lifecycle:` daemon.log lines (internal/lifecycle,
// docs/explanation/sandbox-lifecycle-log.md) time a sandbox's creation phase
// by phase. The daemon starts the trace where it picks the request up and
// hands it down in the context; a launch whose caller started none gets one
// of its own here. Every sbx command run on the way is timed too.

// tracePickupPoll and tracePickupLimit pace the watch for a bootstrap tab
// taking its attach command (tabBootstrap.watchPickup).
var (
	tracePickupPoll  = 100 * time.Millisecond
	tracePickupLimit = 10 * time.Minute
)

// lifecycleTrace returns the trace ctx carries or, when there is none, a new
// one of kind for sandbox, with ctx carrying it.
func (r *Runner) lifecycleTrace(ctx context.Context, kind, sandbox string) (context.Context, *lifecycle.Trace) {
	if tr := lifecycle.From(ctx); tr != nil {
		tr.SetSandbox(sandbox)
		return ctx, tr
	}
	tr := lifecycle.New(lifecycle.Options{Kind: kind, Sandbox: sandbox, Now: r.lifecycleNow, Logf: r.lifecycleLogf})
	return lifecycle.With(ctx, tr), tr
}

// tracedSbxRun is sbxRunner with every command timed on ctx's trace.
func (r *Runner) tracedSbxRun(ctx context.Context) sbx.RunFunc {
	return lifecycle.From(ctx).Run(r.sbxRunner())
}

// tracedSbxRunClient is sbxClient with every attempt timed on ctx's trace.
func (r *Runner) tracedSbxRunClient(ctx context.Context) sbx.Client {
	q := r.sbxClient()
	q.Run = lifecycle.From(ctx).Output(q.Run)
	return q
}

// lifecycleArgs hand tr to the acp-wrapper so it logs its phases under the
// same id and request time, into LifecycleLog when set. None without a trace.
func (r *Runner) lifecycleArgs(tr *lifecycle.Trace) []string {
	if tr == nil {
		return nil
	}
	args := []string{"--lifecycle-id", tr.ID(), "--lifecycle-start", tr.Started().UTC().Format(time.RFC3339Nano)}
	if r.LifecycleLog != "" {
		args = append(args, "--lifecycle-log", r.LifecycleLog)
	}
	return args
}

// watchPickup marks tab_attached on tr once the tab has read its attach
// command — it removes the handoff directory right before it runs `sbx run`
// — or gives up after tracePickupLimit. It only observes.
func (b *tabBootstrap) watchPickup(tr *lifecycle.Trace) {
	if tr == nil {
		return
	}
	limit, poll := tracePickupLimit, tracePickupPoll
	go func() {
		for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(poll) {
			if _, err := os.Stat(b.dir); os.IsNotExist(err) {
				tr.Mark("tab_attached")
				return
			}
		}
	}()
}
