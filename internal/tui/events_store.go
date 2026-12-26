package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// The event store is the TUI's copy of a daemon's state, kept from the
// daemon's event stream (the frames of GET /api/v1/events) rather than by
// polling files. It is source-agnostic: it consumes a channel of api.Event
// frames, hello and reset included, and a refetch func that returns the
// whole state as a full replay has it; the API backend
// ([NewAPIBackend], remote_events.go) feeds it from the daemon's socket.
//
//   - hello{replay:"full"} forgets everything; the created events that
//     follow are the state.
//   - hello{replay:"delta"} keeps the state; the missed events follow.
//   - reset refetches and replaces the state.
//
// Every other frame updates the resources it carries; the store renders
// them as the views the model takes ([ProjectView] with its tasks and Live
// states, [SessionView], [InboxItem]) and offers each feed a fresh snapshot
// when a burst of frames has settled.

// eventsSettle is how long the store waits after a frame for more before
// it renders, so a replay's hundreds of frames make one snapshot.
const eventsSettle = 15 * time.Millisecond

// eventStore holds the resources by id. Only its run goroutine touches it.
type eventStore struct {
	projects map[string]*wireProject         // by project id
	tasks    map[string]map[string]*wireTask // project id -> task name
	sessions map[string]*wireSession         // by session id
	messages map[string]*wireMessage         // by message id
	files    map[string]ProjectView          // projectFiles' view, by project id
	stale    map[string]bool                 // project ids whose files to re-read
	views    map[string]ProjectView          // rendered, by project id
	dirtyP   map[string]bool                 // project ids to re-render

	// projectFiles, when set, reads a project's files for what its resource
	// lacks (repos, dependency reasons, task ages); nil when the store can
	// only see the API.
	projectFiles func(path string) (ProjectView, bool)

	// What changed since the last render.
	projectsDirty, sessionsDirty, inboxDirty bool
}

func newEventStore() *eventStore {
	st := &eventStore{}
	st.clear()
	return st
}

// clear forgets every resource, as a full replay or a refetch starts.
func (st *eventStore) clear() {
	st.projects = map[string]*wireProject{}
	st.tasks = map[string]map[string]*wireTask{}
	st.sessions = map[string]*wireSession{}
	st.messages = map[string]*wireMessage{}
	st.files = map[string]ProjectView{}
	st.stale = map[string]bool{}
	st.views = map[string]ProjectView{}
	st.dirtyP = map[string]bool{}
	st.projectsDirty, st.sessionsDirty, st.inboxDirty = true, true, true
}

// eventEffect is what applying a frame asks of the store's driver.
type eventEffect struct {
	refetch  bool // a reset: replace the state with a refetch
	sessions bool // the sessions changed (the ACP watcher looks again)
}

// apply updates the store with one frame. A frame it cannot decode is
// ignored; the next update of the resource repairs it.
func (st *eventStore) apply(e api.Event) eventEffect {
	var fx eventEffect
	switch e.Type {
	case api.EventHello:
		var h api.Hello
		if json.Unmarshal(e.Data, &h) == nil && h.Replay == api.ReplayFull {
			st.clear()
			fx.sessions = true
		}
	case api.EventReset:
		fx.refetch = true
	case api.EventProjectCreated:
		var p wireProject
		if decode(e, &p) {
			st.putProject(&p)
		}
	case api.EventProjectUpdated:
		var d wireProjectUpdated
		if decode(e, &d) {
			st.putProject(&d.Project)
		}
	case api.EventProjectLive:
		var d wireProjectLive
		if decode(e, &d) {
			if p := st.projects[d.ID]; p != nil {
				p.Live = d.Live
				st.touch(d.ID, false)
			}
		}
	case api.EventProjectRemoved:
		var d wireProjectRemoved
		if decode(e, &d) {
			st.removeProject(d.ID)
		}
	case api.EventTaskCreated:
		var t wireTask
		if decode(e, &t) {
			st.putTask(&t)
		}
	case api.EventTaskUpdated:
		var d wireTaskUpdated
		if decode(e, &d) {
			st.putTask(&d.Task)
		}
	case api.EventTaskRemoved:
		var d wireTaskRemoved
		if decode(e, &d) {
			delete(st.tasks[d.Project], d.Name)
			st.touch(d.Project, true)
		}
	case api.EventQueueUpdated:
		var d wireQueueUpdated
		if decode(e, &d) {
			if p := st.projects[d.Project]; p != nil {
				p.CommitQueue = d.CommitQueue
				if p.Live == nil {
					p.Live = &wireLive{}
				}
				p.Live.Integrating, p.Live.CommitReserved = d.Integrating, d.CommitReserved
				st.touch(d.Project, false)
			}
		}
	case api.EventSessionStarted:
		var s wireSession
		if decode(e, &s) {
			st.sessions[s.ID] = &s
			st.sessionsDirty, fx.sessions = true, true
		}
	case api.EventSessionUpdated:
		var d wireSessionUpdated
		if decode(e, &d) {
			st.sessions[d.Session.ID] = &d.Session
			st.sessionsDirty, fx.sessions = true, true
		}
	case api.EventSessionEnded:
		var d wireID
		if decode(e, &d) {
			delete(st.sessions, d.ID)
			st.sessionsDirty, fx.sessions = true, true
		}
	case api.EventMessageCreated, api.EventMessageClosed:
		var m wireMessage
		if decode(e, &m) && m.ID != "" {
			st.messages[m.ID] = &m
			st.inboxDirty = true
		}
	case api.EventMessageRemoved:
		var d wireID
		if decode(e, &d) {
			delete(st.messages, d.ID)
			st.inboxDirty = true
		}
	}
	return fx
}

// load replaces the state with evs, a refetch's full-replay events.
func (st *eventStore) load(evs []api.Event) {
	st.clear()
	for _, e := range evs {
		st.apply(e)
	}
}

func decode(e api.Event, v any) bool { return json.Unmarshal(e.Data, v) == nil }

func (st *eventStore) putProject(p *wireProject) {
	if p.ID == "" {
		return
	}
	st.projects[p.ID] = p
	st.touch(p.ID, true)
}

func (st *eventStore) putTask(t *wireTask) {
	if t.Project == "" || t.Name == "" {
		return
	}
	if st.tasks[t.Project] == nil {
		st.tasks[t.Project] = map[string]*wireTask{}
	}
	st.tasks[t.Project][t.Name] = t
	st.touch(t.Project, true)
}

func (st *eventStore) removeProject(id string) {
	delete(st.projects, id)
	delete(st.tasks, id)
	delete(st.files, id)
	delete(st.views, id)
	st.projectsDirty = true
}

// touch marks a project for re-rendering; files when its files changed too
// (any project or task file event), not only its live state.
func (st *eventStore) touch(id string, files bool) {
	st.dirtyP[id] = true
	if files {
		st.stale[id] = true
	}
	st.projectsDirty = true
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

// projectViews renders the projects in ScanProjects' order, re-rendering
// only the ones that changed.
func (st *eventStore) projectViews() []ProjectView {
	for id := range st.dirtyP {
		p := st.projects[id]
		if p == nil {
			continue
		}
		if st.stale[id] && st.projectFiles != nil {
			if v, ok := st.projectFiles(p.Path); ok {
				st.files[id] = v
			} else {
				delete(st.files, id)
			}
		}
		st.views[id] = projectViewOf(p, st.tasks[id], st.files[id])
	}
	clear(st.dirtyP)
	clear(st.stale)
	out := make([]ProjectView, 0, len(st.views))
	for _, v := range st.views {
		out = append(out, v)
	}
	sortProjectViews(out)
	return out
}

// projectViewOf renders a project resource and its tasks. files, when its
// Path is set, is the same project read from disk, for the fields the API
// does not serve.
func projectViewOf(p *wireProject, tasks map[string]*wireTask, files ProjectView) ProjectView {
	v := ProjectView{
		Name:          filepath.Base(filepath.Dir(p.Path)),
		Path:          p.Path,
		Description:   p.Description,
		Branch:        p.Branch,
		Status:        project.Status(p.Status),
		TaskCounts:    map[task.Status]int{},
		LastUpdate:    p.UpdatedAt,
		Archive:       p.Flags.Archive,
		CronActive:    p.CronActive,
		Cron:          p.Cron,
		WatchingPR:    p.Flags.WatchingPR,
		LoadErr:       p.LoadError,
		Hidden:        p.Flags.Hidden,
		BlockedReason: p.Blocked,
		MaxParallel:   p.MaxParallel,
		Parallelism:   p.Parallelism,
		CommitQueue:   slices.Clone(p.CommitQueue),
		Live:          projectLive(p.Live),
	}
	if v.Name == "." || v.Name == "" {
		v.Name = p.WorkStream
	}
	if p.CreatedAt != nil {
		v.CreatedAt = *p.CreatedAt
	}
	for _, pr := range p.PullReqs {
		v.PullRequests = append(v.PullRequests, project.PullRequest{Repo: pr.Repo, Number: pr.Number, URL: pr.URL, HeadSHA: pr.HeadSHA, State: pr.State})
	}
	if files.Path != "" {
		v.Repos, v.NewRepos = files.Repos, files.NewRepos
	}
	fileTasks := map[string]TaskView{}
	for _, t := range files.Tasks {
		fileTasks[t.Name] = t
	}
	names := slices.Collect(maps.Keys(tasks))
	// The file backend lists tasks in directory order before sorting by
	// recency, so ties keep the same order here.
	sort.Slice(names, func(i, j int) bool {
		bi, bj := filepath.Base(tasks[names[i]].Path), filepath.Base(tasks[names[j]].Path)
		if bi != bj {
			return bi < bj
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		t := taskViewOf(tasks[name], p.Live)
		if ft, ok := fileTasks[name]; ok {
			t.CreatedAt = ft.CreatedAt
			t.DependsOnReasons = ft.DependsOnReasons
			if p.Live == nil {
				t.DeferredBehind = ft.DeferredBehind
			}
		}
		v.TaskCounts[t.Status]++
		v.Tasks = append(v.Tasks, t)
	}
	sortTasksByRecency(v.Tasks)
	return v
}

// taskViewOf renders a task resource, with its share of the project's live
// state.
func taskViewOf(t *wireTask, live *wireLive) TaskView {
	c := t.Capabilities
	file := task.Task{Model: c.Model, ResolvedModel: c.ResolvedModel, Harness: c.Harness, ResolvedHarness: c.ResolvedHarness}
	v := TaskView{
		Name:             t.Name,
		Model:            file.DisplayModel(),
		Harness:          file.DisplayHarness(),
		StaticMCPs:       slices.Clone(c.StaticMCPs),
		Status:           task.Status(t.Status),
		Path:             t.Path,
		DependsOn:        slices.Clone(t.DependsOn),
		Attempts:         t.Attempts,
		Worktree:         t.Worktree,
		QueuePos:         t.QueuePosition,
		WaitingOn:        nilIfEmpty(t.WaitingOn),
		Exclusive:        t.Exclusive,
		ExclusiveReason:  t.ExclusiveReason,
		RequestedModel:   c.Model,
		ResolvedModel:    c.ResolvedModel,
		RequestedHarness: c.Harness,
		ResolvedHarness:  c.ResolvedHarness,
		Description:      t.Description,
		FailureReason:    t.FailureReason,
		BlockedReason:    t.BlockedReason,
		Summary:          t.Output.Summary,
		TaskBranch:       t.TaskBranch,
		CreatedFiles:     nilIfEmpty(t.Output.CreatedFiles),
		Areas:            nilIfEmpty(t.Areas),
		Live:             taskLive(live, t.Name),
	}
	// The API reports the default harness for a task that names none; the
	// task file leaves it empty.
	if v.RequestedHarness == task.HarnessDefault {
		v.RequestedHarness = ""
	}
	for _, r := range c.Policies {
		v.Policies = append(v.Policies, policy.Rule{Action: policy.Action(r.Action), Kind: policy.Kind(r.Type), Resource: r.Resource})
	}
	for _, cm := range t.Output.Commits {
		v.Commits = append(v.Commits, task.Commit{Repo: cm.Repo, Hash: cm.Hash})
	}
	if t.CompletedAt != nil {
		v.CompletedAt = *t.CompletedAt
	}
	if t.SucceededAt != nil {
		v.SucceededAt = *t.SucceededAt
	}
	if t.Touches != nil {
		v.Touches = append([]string{}, (*t.Touches)...)
	}
	if in := t.Integration; in != nil {
		v.Integration = &TaskIntegration{Result: in.Result, Repo: in.Repo, Files: slices.Clone(in.Files), Attempts: in.Attempts}
	}
	for _, g := range t.Gates {
		tg := TaskGate{Kind: g.Kind, Result: g.Result, Prompt: g.Prompt, Summary: g.Summary, Findings: g.Findings}
		if g.At != nil {
			tg.At = *g.At
		}
		v.Gates = append(v.Gates, tg)
	}
	if live != nil && live.Deferred != nil {
		for _, d := range live.Deferred.OverlapDetail {
			if d.Task == t.Name {
				v.DeferredBehind = append(v.DeferredBehind, TaskOverlap{Behind: d.Behind, Reason: d.Reason})
			}
		}
	}
	return v
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return slices.Clone(s)
}

// projectLive renders a project's live block as the states the views show,
// most pressing first; nil when nothing is going on.
func projectLive(l *wireLive) []LiveState {
	if l == nil {
		return nil
	}
	var out []LiveState
	add := func(state, detail string) { out = append(out, LiveState{State: state, Detail: detail}) }
	if d := l.Deferred; d != nil {
		if detail := deferredDetail(d); detail != "" {
			add(LiveDeferred, detail)
		}
	}
	if l.ReviewPoll != nil {
		add(LiveReviewPoll, l.ReviewPoll.Schedule)
	}
	if l.ReviewAgentInFlight {
		add(LiveReviewing, "")
	}
	if l.Integrating != "" {
		add(LiveIntegrating, l.Integrating)
	} else if l.CommitReserved {
		add(LiveCommitReserved, "")
	}
	if len(l.RunningTasks) > 0 {
		add(LiveRunning, strings.Join(l.RunningTasks, ", "))
	}
	if l.WolfInFlight {
		add(LiveWolf, "")
	}
	if l.CleanupInFlight {
		add(LiveCleanup, "")
	}
	var fails []string
	for _, f := range []struct {
		what string
		n    int
	}{{"planning", l.PlanningFailures}, {"project", l.ProjectFailures}, {"review", l.ReviewErrors}} {
		if f.n > 0 {
			fails = append(fails, fmt.Sprintf("%s %d", f.what, f.n))
		}
	}
	if len(fails) > 0 {
		add(LiveFailures, strings.Join(fails, ", "))
	}
	return out
}

// deferredDetail says what a deferral waits on: "overlap a, b", "task cap",
// "AC power", joined.
func deferredDetail(d *wireDeferred) string {
	var parts []string
	if len(d.Overlap) > 0 {
		parts = append(parts, "overlap "+strings.Join(d.Overlap, ", "))
	}
	if d.Cap {
		parts = append(parts, "task cap")
	}
	if d.Power {
		parts = append(parts, "AC power")
	}
	return strings.Join(parts, "; ")
}

// taskLive is the task's share of its project's live block.
func taskLive(l *wireLive, name string) []LiveState {
	if l == nil {
		return nil
	}
	var out []LiveState
	if slices.Contains(l.RunningTasks, name) {
		out = append(out, LiveState{State: LiveRunning})
	}
	if l.Integrating == name {
		out = append(out, LiveState{State: LiveIntegrating})
	}
	if d := l.Deferred; d != nil && slices.Contains(d.Overlap, name) {
		var behind []string
		for _, o := range d.OverlapDetail {
			if o.Task == name {
				behind = append(behind, o.Behind)
			}
		}
		detail := ""
		if len(behind) > 0 {
			detail = "behind " + strings.Join(behind, ", ")
		}
		out = append(out, LiveState{State: LiveDeferred, Detail: detail})
	}
	return out
}

// sessionViews renders the sessions as the daemon's session feed has them:
// oldest first, ties by id.
func (st *eventStore) sessionViews() []SessionView {
	out := make([]SessionView, 0, len(st.sessions))
	for _, s := range st.sessions {
		out = append(out, sessionViewOf(s))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func sessionViewOf(s *wireSession) SessionView {
	v := SessionView{
		// The daemon's session key, which the model matches against
		// project paths, as the daemon's own session feed has it.
		ID:           s.Key,
		AgentName:    s.Kind,
		TabName:      s.ID,
		Status:       s.Status,
		StartedAt:    s.StartedAt,
		TaskName:     s.Task,
		Interactive:  s.Interactive,
		Harness:      s.Harness,
		Model:        s.Model,
		Prompt:       s.PromptVersion,
		CustomPrompt: s.PromptCustom,
	}
	if v.ID == "" {
		v.ID = s.ID
	}
	if s.ProjectPath != "" {
		v.Project = filepath.Base(filepath.Dir(s.ProjectPath))
	}
	if s.TabName != "" {
		v.TabName = s.TabName
	}
	if s.Sandbox != nil {
		v.SandboxName = s.Sandbox.Name
		v.Mounts = nilIfEmpty(s.Sandbox.Workspaces)
	}
	if s.Gateway != nil {
		v.MCPs = nilIfEmpty(s.Gateway.Servers)
		v.MCPDynamic = s.Gateway.Dynamic
	}
	return v
}

// inboxItems renders the messages, oldest first, as of now, and returns
// when they next change on their own (a message expiring, a claim going
// stale), zero for never.
func (st *eventStore) inboxItems(now time.Time) ([]InboxItem, time.Time) {
	var next time.Time
	soonest := func(t time.Time) {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	out := make([]InboxItem, 0, len(st.messages))
	for _, m := range st.messages {
		it := InboxItem{Message: m.Message, Expired: m.Message.Expired(now)}
		if !it.Expired && !m.ExpiresAt.IsZero() {
			soonest(m.ExpiresAt)
		}
		if m.State == api.MessagesClosed && m.Resolution != nil {
			c := *m.Resolution
			it.Claim = &c
			it.Stalled = now.Sub(c.At) > inboxStallAfter
			if !it.Stalled {
				soonest(c.At.Add(inboxStallAfter + time.Millisecond))
			}
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Message, out[j].Message
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	return out, next
}

// ---------------------------------------------------------------------------
// Driver
// ---------------------------------------------------------------------------

// eventFeeds are the channels runEventStore renders onto. A nil channel is
// a feed nobody wants. Each holds at most one snapshot, the latest: a
// model slow to take one never holds the store up.
type eventFeeds struct {
	projects chan []ProjectView
	sessions chan []SessionView
	inbox    chan []InboxItem
	// wake, when set, gets a non-blocking send whenever the sessions
	// change: the ACP tab watcher's cue to look at the sessions root.
	wake chan struct{}
}

// runEventStore applies frames from stream to st until stream closes or
// ctx is done, refetching on a reset, and offers the feeds a snapshot once
// each burst settles. It closes the feeds when it returns.
func runEventStore(ctx context.Context, st *eventStore, stream <-chan api.Event, refetch func(context.Context) ([]api.Event, error), f eventFeeds, now func() time.Time) {
	defer func() {
		for _, c := range []func(){closer(f.projects), closer(f.sessions), closer(f.inbox)} {
			c()
		}
	}()
	settle := time.NewTimer(time.Hour)
	settle.Stop()
	settling := false
	var expiry <-chan time.Time
	render := func() {
		if st.projectsDirty && f.projects != nil {
			offer(f.projects, st.projectViews())
		}
		if st.sessionsDirty && f.sessions != nil {
			offer(f.sessions, st.sessionViews())
		}
		if f.inbox != nil {
			// The expiry and stall marks change with the clock alone, so the
			// next one is timed on every pass.
			items, next := st.inboxItems(now())
			if st.inboxDirty {
				offer(f.inbox, items)
			}
			expiry = nil
			if !next.IsZero() {
				expiry = time.After(next.Sub(now()))
			}
		}
		st.projectsDirty, st.sessionsDirty, st.inboxDirty = false, false, false
	}
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-stream:
			if !ok {
				return
			}
			fx := st.apply(e)
			if fx.refetch && refetch != nil {
				if evs, err := refetch(ctx); err == nil {
					st.load(evs)
					fx.sessions = true
				}
			}
			if fx.sessions && f.wake != nil {
				select {
				case f.wake <- struct{}{}:
				default:
				}
			}
			if !settling {
				settling = true
				settle.Reset(eventsSettle)
			}
		case <-settle.C:
			// Frames still queued mean the burst has not settled: select
			// picks among ready cases at random, so a starved loop can see
			// the timer before the rest of a replay it already holds.
			if len(stream) > 0 {
				settle.Reset(eventsSettle)
				continue
			}
			settling = false
			render()
		case <-expiry:
			st.inboxDirty = true
			render()
		}
	}
}

// offer replaces whatever snapshot ch holds with v. ch has a buffer of one
// and this is its only sender, so the send never blocks.
func offer[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
		select {
		case <-ch:
		default:
		}
		ch <- v
	}
}

func closer[T any](ch chan T) func() {
	return func() {
		if ch != nil {
			close(ch)
		}
	}
}
