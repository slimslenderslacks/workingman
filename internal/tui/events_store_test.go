package tui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// Frames as the daemon's publisher sends them, written as JSON so the test
// pins the wire shape the store decodes.

func frame(typ, data string) api.Event {
	return api.Event{Type: typ, Data: json.RawMessage(data)}
}

func helloFrame(replay string) api.Event {
	return api.NewEvent(api.EventHello, "", api.CauseDaemon, api.Hello{Replay: replay, Epoch: "1"})
}

const (
	alphaPath = "/w/alpha/project.yaml"
	alphaJSON = `{"id":"p_0.alpha","work_stream":"alpha","path":"/w/alpha/project.yaml","status":"working","branch":"alpha-branch",
		"description":"build it","flags":{"hidden":false,"watching_pr":false},"cron":"","cron_active":false,"max_parallel_tasks":5,
		"pull_requests":[{"repo":"acme/widgets","number":7,"state":"open"}],"commit_queue":[],"created_at":"2026-12-01T10:00:00Z",
		"live":{"sessions":["task"],"running_tasks":["build"],"commit_reserved":false,"wolf_in_flight":false,
			"review_poll":{"schedule":"@every 2m"},
			"deferred":{"overlap":["ship"],"overlap_detail":[{"task":"ship","behind":"build","reason":"internal/**"}]}}}`
	buildJSON = `{"project":"p_0.alpha","name":"build","path":"/w/alpha/tasks/build.yaml","status":"running","attempts":1,
		"depends_on":[],"touches":["internal/**"],"areas":[],"capabilities":{"model":"default","resolved_model":"claude-opus-5-5",
		"harness":"claude-acp","static_mcps":["github"],"policies":[{"action":"allow","type":"network","resource":"example.com"}]},
		"queue_position":0,"waiting_on":[],"output":{"summary":"","commits":[{"repo":"widgets","hash":"abc"}],"created_files":[]}}`
	shipJSON = `{"project":"p_0.alpha","name":"ship","path":"/w/alpha/tasks/ship.yaml","status":"ready","attempts":0,
		"depends_on":["build"],"touches":null,"areas":[],"capabilities":{"model":"default","harness":"claude-acp","static_mcps":[],"policies":[]},
		"waiting_on":[],"output":{"commits":[],"created_files":[]}}`
	bravoJSON = `{"id":"p_0.bravo","work_stream":"bravo","path":"/w/bravo/project.yaml","status":"blocked","blocked_reason":"stuck",
		"flags":{"hidden":true},"commit_queue":[],"live":null}`
	sessJSON = `{"id":"task-alpha-build","key":"/w/alpha/project.yaml#task:build","kind":"task","project":"p_0.alpha",
		"project_path":"/w/alpha/project.yaml","task":"build","started_at":"2026-12-01T10:05:00Z","interactive":false,
		"status":"running","harness":"claude-acp","model":"default","sandbox":{"name":"alpha-build","workspaces":["/wt/build"]},
		"gateway":{"requested":["github"],"servers":["github"],"dynamic":true},"acp":{"status":"running","attachable":true}}`
)

func messageJSON(id, state, created string, resolution string) string {
	if resolution == "" {
		resolution = "null"
	}
	return `{"id":"` + id + `","kind":"request","from":{"agent":"step-up","sandbox":"sb"},"recipient":"operator",
		"subject":"allow?","body":"b","options":["approve","deny"],"created_at":"` + created + `",
		"expires_at":"2099-01-01T00:00:00Z","state":"` + state + `","expired":false,"resolution":` + resolution + `}`
}

func replayFrames() []api.Event {
	return []api.Event{
		helloFrame(api.ReplayFull),
		frame(api.EventProjectCreated, alphaJSON),
		frame(api.EventProjectCreated, bravoJSON),
		frame(api.EventTaskCreated, buildJSON),
		frame(api.EventTaskCreated, shipJSON),
		frame(api.EventSessionStarted, sessJSON),
		frame(api.EventMessageCreated, messageJSON("m1", "open", "2026-12-01T10:00:00Z", "")),
	}
}

func applyAll(st *eventStore, evs []api.Event) (fx eventEffect) {
	for _, e := range evs {
		f := st.apply(e)
		fx.refetch = fx.refetch || f.refetch
		fx.sessions = fx.sessions || f.sessions
	}
	return fx
}

func findView(t *testing.T, views []ProjectView, name string) ProjectView {
	t.Helper()
	for _, v := range views {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no project %s in %d views", name, len(views))
	return ProjectView{}
}

func findTask(t *testing.T, v ProjectView, name string) TaskView {
	t.Helper()
	for _, tv := range v.Tasks {
		if tv.Name == name {
			return tv
		}
	}
	t.Fatalf("no task %s in %s", name, v.Name)
	return TaskView{}
}

// A full replay builds the projects with their tasks and live states, the
// sessions and the inbox.
func TestEventStoreFullReplay(t *testing.T) {
	st := newEventStore()
	if fx := applyAll(st, replayFrames()); !fx.sessions || fx.refetch {
		t.Errorf("effect = %+v", fx)
	}
	views := st.projectViews()
	if len(views) != 2 {
		t.Fatalf("views = %d", len(views))
	}
	a := findView(t, views, "alpha")
	if a.Path != alphaPath || a.Branch != "alpha-branch" || a.MaxParallel != 5 || a.TaskCounts[task.StatusRunning] != 1 ||
		a.TaskCounts[task.StatusReady] != 1 || len(a.PullRequests) != 1 || a.PullRequests[0].Number != 7 || a.CreatedAt.IsZero() {
		t.Errorf("alpha = %+v", a)
	}
	if got := liveSummary(a.Live); got != "deferred: overlap ship · review_poll: @every 2m · running: build" {
		t.Errorf("alpha live = %q", got)
	}
	build := findTask(t, a, "build")
	if build.Model != "claude-opus-5-5" || build.Harness != "claude-acp" || build.RequestedHarness != "" ||
		len(build.Policies) != 1 || build.Policies[0].Resource != "example.com" || len(build.Commits) != 1 ||
		strings.Join(build.Touches, ",") != "internal/**" || liveSummary(build.Live) != "running" {
		t.Errorf("build = %+v", build)
	}
	ship := findTask(t, a, "ship")
	if ship.Touches != nil || liveSummary(ship.Live) != "deferred: behind build" ||
		len(ship.DeferredBehind) != 1 || ship.DeferredBehind[0] != (TaskOverlap{Behind: "build", Reason: "internal/**"}) {
		t.Errorf("ship = %+v", ship)
	}
	if b := findView(t, views, "bravo"); !b.Hidden || b.BlockedReason != "stuck" || b.Live != nil || len(b.Tasks) != 0 {
		t.Errorf("bravo = %+v", b)
	}

	sess := st.sessionViews()
	if len(sess) != 1 {
		t.Fatalf("sessions = %+v", sess)
	}
	s := sess[0]
	if s.ID != "/w/alpha/project.yaml#task:build" || s.TabName != "task-alpha-build" || s.Project != "alpha" || s.AgentName != "task" ||
		s.SandboxName != "alpha-build" || strings.Join(s.Mounts, ",") != "/wt/build" || strings.Join(s.MCPs, ",") != "github" || !s.MCPDynamic {
		t.Errorf("session = %+v", s)
	}

	items, next := st.inboxItems(time.Now())
	if len(items) != 1 || items[0].Message.ID != "m1" || !items[0].open() || !items[0].operatorRequest() {
		t.Errorf("inbox = %+v", items)
	}
	if next.IsZero() {
		t.Error("no expiry deadline for an open message")
	}
}

// Deltas update, add and remove resources; a hello with a delta keeps the
// state and a full one replaces it.
func TestEventStoreDeltas(t *testing.T) {
	st := newEventStore()
	applyAll(st, replayFrames())
	st.projectViews()

	applyAll(st, []api.Event{
		helloFrame(api.ReplayDelta),
		frame(api.EventTaskStatus, `{"project":"p_0.alpha","name":"ship","from":"ready","to":"running"}`),
		frame(api.EventTaskUpdated, `{"project":"p_0.alpha","name":"ship","changed":["status"],"task":`+strings.Replace(shipJSON, `"ready"`, `"running"`, 1)+`}`),
		frame(api.EventProjectLive, `{"id":"p_0.alpha","live":{"running_tasks":["build","ship"],"wolf_in_flight":true,"planning_failures":2}}`),
		frame(api.EventQueueUpdated, `{"project":"p_0.alpha","commit_queue":["build"],"integrating":"build","commit_reserved":true}`),
		frame(api.EventProjectUpdated, `{"id":"p_0.bravo","changed":["status"],"project":`+strings.Replace(bravoJSON, `"blocked"`, `"working"`, 1)+`}`),
	})
	views := st.projectViews()
	a := findView(t, views, "alpha")
	if findTask(t, a, "ship").Status != task.StatusRunning || strings.Join(a.CommitQueue, ",") != "build" {
		t.Errorf("alpha after deltas = %+v", a)
	}
	if got := liveSummary(a.Live); got != "integrating: build · running: build, ship · wolf · failures: planning 2" {
		t.Errorf("alpha live = %q", got)
	}
	if got := liveSummary(findTask(t, a, "build").Live); got != "running · integrating" {
		t.Errorf("build live = %q", got)
	}
	if findView(t, views, "bravo").Status != "working" {
		t.Error("bravo's project.updated not applied")
	}

	applyAll(st, []api.Event{
		frame(api.EventTaskRemoved, `{"project":"p_0.alpha","name":"build"}`),
		frame(api.EventProjectRemoved, `{"id":"p_0.bravo","path":"/w/bravo/project.yaml"}`),
		frame(api.EventSessionEnded, `{"id":"task-alpha-build","kind":"task","outcome":"ended"}`),
		frame(api.EventMessageRemoved, `{"id":"m1"}`),
		frame(api.EventIntakeCreated, `{"project":"p_0.alpha","name":"x"}`), // ignored
	})
	views = st.projectViews()
	if len(views) != 1 || len(views[0].Tasks) != 1 || views[0].TaskCounts[task.StatusRunning] != 1 {
		t.Errorf("after removals = %+v", views)
	}
	if len(st.sessionViews()) != 0 {
		t.Error("session.ended left the session")
	}
	if items, _ := st.inboxItems(time.Now()); len(items) != 0 {
		t.Error("message.removed left the message")
	}

	// A new full replay starts over.
	applyAll(st, []api.Event{helloFrame(api.ReplayFull), frame(api.EventProjectCreated, bravoJSON)})
	if views := st.projectViews(); len(views) != 1 || views[0].Name != "bravo" {
		t.Errorf("after a second full replay = %+v", views)
	}
}

// A claimed message stays, greyed, until it is removed, and is marked
// stalled once its claim has waited inboxStallAfter.
func TestEventStoreInboxClaim(t *testing.T) {
	st := newEventStore()
	st.deliveries = func(id string) []string { return []string{"slack:" + id} }
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	res := `{"id":"m1","outcome":"answered","response":"approve","at":"` + at.Format(time.RFC3339) + `"}`
	applyAll(st, []api.Event{
		helloFrame(api.ReplayFull),
		frame(api.EventMessageCreated, messageJSON("m2", "open", "2026-12-01T10:01:00Z", "")),
		frame(api.EventMessageClosed, messageJSON("m1", "closed", "2026-12-01T09:00:00Z", res)),
	})
	items, next := st.inboxItems(at.Add(time.Second))
	if len(items) != 2 || items[0].Message.ID != "m1" || items[0].Claim == nil || items[0].Stalled || items[0].open() ||
		strings.Join(items[0].DeliveredTo, ",") != "slack:m1" {
		t.Fatalf("items = %+v", items)
	}
	if want := at.Add(inboxStallAfter + time.Millisecond); !next.Equal(want) {
		t.Errorf("next = %v, want the claim's stall at %v", next, want)
	}
	if items, _ := st.inboxItems(at.Add(inboxStallAfter + time.Second)); !items[0].Stalled {
		t.Error("an old claim is not stalled")
	}
}

// A reset frame asks for a refetch, whose events replace the state.
func TestEventStoreReset(t *testing.T) {
	st := newEventStore()
	applyAll(st, replayFrames())
	if fx := applyAll(st, []api.Event{helloFrame(api.ReplayReset), frame(api.EventReset, `{"cursor":9}`)}); !fx.refetch {
		t.Fatal("reset did not ask for a refetch")
	}
	// Until the refetch, the state stands.
	if len(st.projectViews()) != 2 {
		t.Error("the reset frame dropped the state")
	}
	st.load([]api.Event{frame(api.EventProjectCreated, bravoJSON)})
	if views := st.projectViews(); len(views) != 1 || views[0].Name != "bravo" {
		t.Errorf("after the refetch = %+v", views)
	}
	if len(st.sessionViews()) != 0 {
		t.Error("the refetch kept a session it did not list")
	}
}

// The store reads a project's files for what its resource lacks, and only
// when a file event names the project, not for a live-only change.
func TestEventStoreProjectFiles(t *testing.T) {
	st := newEventStore()
	reads := 0
	created := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	st.projectFiles = func(path string) (ProjectView, bool) {
		reads++
		return ProjectView{Path: path, Repos: nil, Tasks: []TaskView{
			{Name: "ship", CreatedAt: created, DependsOnReasons: map[string]string{"build": "needs the binary"}},
		}}, true
	}
	applyAll(st, replayFrames())
	ship := findTask(t, findView(t, st.projectViews(), "alpha"), "ship")
	if !ship.CreatedAt.Equal(created) || ship.DependsOnReasons["build"] != "needs the binary" {
		t.Errorf("ship = %+v", ship)
	}
	if reads != 2 {
		t.Errorf("reads = %d, want one per project", reads)
	}
	st.apply(frame(api.EventProjectLive, `{"id":"p_0.alpha","live":null}`))
	st.projectViews()
	if reads != 2 {
		t.Errorf("a live-only change read the files (%d reads)", reads)
	}
	st.apply(frame(api.EventTaskUpdated, `{"task":`+shipJSON+`}`))
	st.projectViews()
	if reads != 3 {
		t.Errorf("a task change did not read the files (%d reads)", reads)
	}
}

// runEventStore renders a settled burst once per feed, refetches on a
// reset, wakes the ACP watcher on session events and closes the feeds when
// the stream ends.
func TestRunEventStore(t *testing.T) {
	// The replay is queued before the store runs, so it is one burst however
	// the goroutines are scheduled.
	stream := make(chan api.Event, len(replayFrames()))
	for _, e := range replayFrames() {
		stream <- e
	}
	f := eventFeeds{
		projects: make(chan []ProjectView, 1),
		sessions: make(chan []SessionView, 1),
		inbox:    make(chan []InboxItem, 1),
		wake:     make(chan struct{}, 1),
	}
	refetched := make(chan struct{}, 1)
	refetch := func(context.Context) ([]api.Event, error) {
		refetched <- struct{}{}
		return []api.Event{frame(api.EventProjectCreated, bravoJSON)}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		runEventStore(ctx, newEventStore(), stream, refetch, f, time.Now)
		close(done)
	}()
	if views := recvFeed(t, f.projects); len(views) != 2 {
		t.Errorf("projects = %d", len(views))
	}
	if sess := recvFeed(t, f.sessions); len(sess) != 1 {
		t.Errorf("sessions = %d", len(sess))
	}
	if items := recvFeed(t, f.inbox); len(items) != 1 {
		t.Errorf("inbox = %d", len(items))
	}
	select {
	case <-f.wake:
	default:
		t.Error("the replay's sessions did not wake the ACP watcher")
	}

	stream <- frame(api.EventProjectLive, `{"id":"p_0.alpha","live":null}`)
	if views := recvFeed(t, f.projects); findView(t, views, "alpha").Live != nil {
		t.Error("project.live not rendered")
	}
	select {
	case <-f.sessions:
		t.Error("a project change re-sent the sessions")
	case <-time.After(5 * eventsSettle):
	}

	stream <- frame(api.EventReset, `{"cursor":3}`)
	<-refetched
	if views := recvFeed(t, f.projects); len(views) != 1 || views[0].Name != "bravo" {
		t.Errorf("after the reset = %+v", views)
	}
	close(stream)
	<-done
	if _, ok := <-f.projects; ok {
		t.Error("projects feed left open")
	}
}

func recvFeed[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatal("feed closed")
		}
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot")
	}
	var zero T
	return zero
}

// The event backend over a hand-fed stream: the store's feeds, the inbox
// over a real post-office store, and an ACP tab for a session the stream
// announces, found without polling the sessions root.
func TestEventBackendFeeds(t *testing.T) {
	sessRoot := t.TempDir()
	poRoot := filepath.Join(t.TempDir(), "post-office")
	stream := make(chan api.Event, 16)
	b := &EventBackend{
		Stream:         func(context.Context) <-chan api.Event { return stream },
		SessionsRoot:   sessRoot,
		PostOfficeRoot: poRoot,
		ReadFiles:      true,
	}
	for _, e := range replayFrames() { // queued first: one burst
		stream <- e
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	feeds := b.Open(ctx)
	if feeds.Projects == nil || feeds.Sessions == nil || feeds.ACP == nil || feeds.Inbox == nil || feeds.Status != "" {
		t.Fatalf("feeds = %+v", feeds)
	}
	if views := recvFeed(t, feeds.Projects); len(views) != 2 {
		t.Errorf("projects = %d", len(views))
	}
	if items := recvFeed(t, feeds.Inbox); len(items) != 1 {
		t.Errorf("inbox = %d", len(items))
	}
	recvFeed(t, feeds.Sessions)

	// The watcher has listed the (empty) root; a starting session appears
	// on disk, and only the session event makes the watcher look again.
	if err := (session.Store{Root: sessRoot}).Write(session.Session{ID: "task-alpha-ship", Status: session.StatusStarting,
		CreatedAt: time.Now(), Kind: "task", ProjectPath: alphaPath, TaskPath: "/w/alpha/tasks/ship.yaml"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-feeds.ACP:
		t.Fatalf("tab event %+v before any session event", ev)
	case <-time.After(700 * time.Millisecond):
	}
	stream <- frame(api.EventSessionStarted, strings.ReplaceAll(sessJSON, "build", "ship"))
	if ev := recvFeed(t, feeds.ACP); ev.kind != acpTabStarting || ev.id != "task-alpha-ship" {
		t.Errorf("tab event = %+v", ev)
	}

	// Dismissing a tab removes the session and the watcher drops the tab.
	if err := b.RemoveSession("task-alpha-ship"); err != nil {
		t.Fatal(err)
	}
	if ev := recvFeed(t, feeds.ACP); ev.kind != acpTabRemoved || ev.id != "task-alpha-ship" {
		t.Errorf("after remove = %+v", ev)
	}
	if _, err := os.Stat(filepath.Join(sessRoot, "task-alpha-ship")); !os.IsNotExist(err) {
		t.Errorf("session dir: %v", err)
	}

	// Claims go to the post-office store.
	if _, err := b.Claim(postoffice.Resolution{ID: "nope", Outcome: postoffice.OutcomeDismissed}); err == nil {
		t.Error("claiming a missing message succeeded")
	}
}
