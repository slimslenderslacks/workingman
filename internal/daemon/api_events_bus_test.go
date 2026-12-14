package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/tui"
)

// WithEventBus runs the publisher without the API, and WithAPI(off) leaves
// it running.
func TestWithEventBus(t *testing.T) {
	root := writeFixtureRoot(t)
	off, err := api.ParseConfig("off", "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		opts []Option
		want bool
	}{
		{"none", nil, false},
		{"api off", []Option{WithAPI(off)}, false},
		{"bus", []Option{WithEventBus()}, true},
		{"bus then api off", []Option{WithEventBus(), WithAPI(off)}, true},
		{"api off then bus", []Option{WithAPI(off), WithEventBus()}, true},
	} {
		d, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), tc.opts...)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Events() != nil; got != tc.want {
			t.Errorf("%s: Events() set = %v", tc.name, got)
		}
		if d.API() != nil {
			t.Errorf("%s: an API server without the API", tc.name)
		}
	}
}

// A message is message.created, message.closed when claimed, and
// message.removed once post-office finalises it; one finalised unseen as
// claimed is message.closed and message.removed together.
func TestEventsMessageLifecycle(t *testing.T) {
	root := writeFixtureRoot(t)
	sessRoot := t.TempDir()
	d, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), WithRunner(&runner.Runner{AcpLauncher: stubLauncher{}, SessionsRoot: sessRoot}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctx = ctx
	d.events = newEventPublisher(d)
	d.events.prime(ctx)
	po, err := postoffice.Open(postoffice.DefaultDir(sessRoot))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	put := func(subject string) postoffice.Message {
		m := postoffice.Message{
			Version: postoffice.Version, ID: postoffice.NewID(now), Kind: postoffice.KindRequest,
			From: postoffice.Sender{Agent: "step-up", Sandbox: "step-up"}, Recipient: postoffice.RecipientOperator,
			Subject: subject, Body: "allow it?", Options: []string{"approve", "deny"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}
		if err := po.Put(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	claim := func(id string) {
		if _, err := po.Claim(postoffice.Resolution{ID: id, Outcome: postoffice.OutcomeAnswered, Response: "approve",
			Responder: &postoffice.Responder{Kind: postoffice.ResponderOperator, Via: "tui"}}); err != nil {
			t.Fatal(err)
		}
	}
	pass := func() []api.Event { return d.events.pass(ctx) }

	a := put("first")
	if evs := pass(); types(evs) != api.EventMessageCreated {
		t.Fatalf("after put: %s", types(evs))
	}
	claim(a.ID)
	evs := pass()
	if types(evs) != api.EventMessageClosed || decode[MessageResource](t, evs[0]).State != api.MessagesClosed {
		t.Fatalf("after claim: %s", types(evs))
	}
	if _, err := po.Finalize(a.ID); err != nil {
		t.Fatal(err)
	}
	evs = pass()
	if types(evs) != api.EventMessageRemoved || decode[MessageRemovedEvent](t, evs[0]).ID != a.ID {
		t.Fatalf("after finalize: %s", types(evs))
	}

	b := put("second")
	pass()
	claim(b.ID)
	if _, err := po.Finalize(b.ID); err != nil {
		t.Fatal(err)
	}
	evs = pass()
	if got := types(evs); got != api.EventMessageClosed+","+api.EventMessageRemoved {
		t.Fatalf("after claim and finalize in one pass: %s", got)
	}
}

// The integrated TUI's event backend over a running daemon's in-process
// hub, with the API off: the projects feed carries the work streams with
// their tasks, follows a task file's change, and shows a running task agent
// as live state; the sessions feed lists the agent.
func TestHubBackendIntegrated(t *testing.T) {
	root := writeFixtureRoot(t)
	d, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}),
		WithRuntimeInfo(RuntimeInfo{WorkspaceManager: "stub", Headless: true}), WithEventBus())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	feeds := tui.NewHubBackend(d.Events(), nil, "", "", nil).Open(ctx)
	if feeds.ACP != nil || feeds.Inbox != nil {
		t.Error("ACP or inbox feed without a sessions root or post-office store")
	}
	alpha := filepath.Join(root, "alpha", "project.yaml")
	waitProject := func(what string, ok func(tui.ProjectView) bool) tui.ProjectView {
		t.Helper()
		timeout := time.After(10 * time.Second)
		var last []tui.ProjectView
		for {
			select {
			case views := <-feeds.Projects:
				last = views
				for _, v := range views {
					if v.Path == alpha && ok(v) {
						return v
					}
				}
			case <-timeout:
				t.Fatalf("no projects snapshot with %s; last %+v", what, last)
			}
		}
	}
	taskOf := func(v tui.ProjectView, name string) *tui.TaskView {
		for i := range v.Tasks {
			if v.Tasks[i].Name == name {
				return &v.Tasks[i]
			}
		}
		return nil
	}

	v := waitProject("alpha's tasks", func(v tui.ProjectView) bool { return len(v.Tasks) == 2 })
	if v.Name != "alpha" || v.Branch != "alpha-branch" || v.TaskCounts[task.StatusFailed] != 1 ||
		len(v.Repos) != 1 || v.Repos[0].Name != "widgets" || len(v.PullRequests) != 1 || !v.CronActive {
		t.Errorf("alpha = %+v", v)
	}
	if ship := taskOf(v, "ship"); ship == nil || ship.Status != task.StatusReady || strings.Join(ship.DependsOn, ",") != "build" || ship.CreatedAt.IsZero() {
		t.Errorf("ship = %+v", ship)
	}

	if err := writeFile(filepath.Join(root, "alpha", "tasks", "ship.yaml"), []byte("name: ship\ndescription: ship it\ndepends_on: [build]\nstatus: running\nattempts: 1\n")); err != nil {
		t.Fatal(err)
	}
	d.markSnapshotDirty()
	waitProject("ship running", func(v tui.ProjectView) bool {
		s := taskOf(v, "ship")
		return s != nil && s.Status == task.StatusRunning && s.Attempts == 1
	})

	d.trackSession(taskSessionKey(alpha, "ship"), newStubSession("task-alpha-ship"), agent.TaskAgent, "ship", nil)
	v = waitProject("ship's live state", func(v tui.ProjectView) bool {
		s := taskOf(v, "ship")
		return s != nil && len(s.Live) > 0
	})
	if s := taskOf(v, "ship"); s.Live[0].State != tui.LiveRunning {
		t.Errorf("ship live = %+v", s.Live)
	}
	if !strings.Contains(liveText(v.Live), "running: ship") {
		t.Errorf("alpha live = %+v", v.Live)
	}
	timeout := time.After(10 * time.Second)
	for {
		select {
		case sessions := <-feeds.Sessions:
			for _, s := range sessions {
				if s.AgentName == "task" && s.TaskName == "ship" && s.Project == "alpha" && strings.HasPrefix(s.ID, alpha) {
					return
				}
			}
		case <-timeout:
			t.Fatal("the sessions feed never listed ship's agent")
		}
	}
}

func liveText(live []tui.LiveState) string {
	var parts []string
	for _, s := range live {
		parts = append(parts, s.String())
	}
	return strings.Join(parts, " · ")
}
