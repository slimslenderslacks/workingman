package tui

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
)

// The read side of the API backend ([APIBackend]): the daemon's state over
// its API socket. A refetch lists the resources (GET /projects, each
// project's /tasks, /sessions, /messages) and turns them into the events a
// full replay would send, so the event store (events_store.go) takes them
// as it takes the in-process hub's; the stream is GET /events, read as SSE,
// resumed with Last-Event-ID whenever it drops.

// Reconnect pacing for a dropped event stream: the first retry comes at
// once, then the pause doubles up to remoteRetryMax.
const (
	remoteRetryMin = 250 * time.Millisecond
	remoteRetryMax = 10 * time.Second
)

// remoteRefetch reads the daemon's state over c as a full replay's events:
// a hello{replay:"full"}, then project.created, task.created,
// session.started and message.created for every resource.
func remoteRefetch(ctx context.Context, c *api.Client) ([]api.Event, error) {
	projects, err := api.ListProjects[json.RawMessage](ctx, c, api.ProjectQuery{Hidden: api.HiddenAny, Root: -1})
	if err != nil {
		return nil, err
	}
	hello, _ := json.Marshal(api.Hello{Cursor: projects.Cursor, Replay: api.ReplayFull})
	evs := []api.Event{{Type: api.EventHello, Data: hello}}
	var ids []string
	for _, raw := range projects.Items {
		var p struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &p) != nil || p.ID == "" {
			continue
		}
		ids = append(ids, p.ID)
		evs = append(evs, api.Event{Type: api.EventProjectCreated, Project: p.ID, Data: raw})
	}
	for _, id := range ids {
		tasks, err := api.ListTasks[json.RawMessage](ctx, c, id)
		if err != nil {
			// The project went between the two reads; its removal follows.
			var se *api.StatusError
			if errors.As(err, &se) && se.Status == 404 {
				continue
			}
			return nil, err
		}
		for _, raw := range tasks.Items {
			evs = append(evs, api.Event{Type: api.EventTaskCreated, Project: id, Data: raw})
		}
	}
	sessions, err := api.ListSessions[json.RawMessage](ctx, c, api.SessionQuery{})
	if err != nil {
		return nil, err
	}
	for _, raw := range sessions.Items {
		evs = append(evs, api.Event{Type: api.EventSessionStarted, Data: raw})
	}
	// Open messages only: a closed one listed here could as well be long
	// finalised, and the inbox shows what is still in post-office's inbox.
	messages, err := api.ListMessages[json.RawMessage](ctx, c, api.MessageQuery{State: api.MessagesOpen})
	if err != nil {
		return nil, err
	}
	for _, raw := range messages.Items {
		evs = append(evs, api.Event{Type: api.EventMessageCreated, Data: raw})
	}
	return evs, nil
}

// remoteStream delivers initial, then the frames of GET /events, on the
// returned channel until ctx is done. A stream that ends or fails is opened
// again after the last id it delivered, so the store sees a new hello
// (delta, or reset when the daemon restarted) rather than a closed channel.
// observe, when set, sees every frame first, from the goroutine that sends.
func remoteStream(ctx context.Context, c *api.Client, initial []api.Event, observe func(api.Event)) <-chan api.Event {
	out := make(chan api.Event)
	go func() {
		defer close(out)
		send := func(e api.Event) bool {
			if observe != nil {
				observe(e)
			}
			select {
			case out <- e:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, e := range initial {
			if !send(e) {
				return
			}
		}
		lastID := ""
		wait := time.Duration(0)
		for ctx.Err() == nil {
			got := false
			err := c.Events(ctx, lastID, nil, func(se api.StreamEvent) error {
				got = true
				if se.ID != "" {
					lastID = se.ID
				}
				if !send(se.Event) {
					return ctx.Err()
				}
				return nil
			})
			if ctx.Err() != nil {
				return
			}
			_ = err // the next attempt says whether the daemon is back
			switch {
			case got:
				wait = 0
			case wait == 0:
				wait = remoteRetryMin
			default:
				wait = min(2*wait, remoteRetryMax)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
	return out
}

// remoteIndex maps the TUI's keys to the API's: a work stream's project.yaml
// path to its project id, and a task file's path to its project id and
// name. It is kept from the frames the store gets, as they pass.
type remoteIndex struct {
	mu       sync.Mutex
	projects map[string]string // project.yaml path -> project id
	paths    map[string]string // project id -> project.yaml path
	tasks    map[string][2]string
}

func newRemoteIndex() *remoteIndex {
	return &remoteIndex{projects: map[string]string{}, paths: map[string]string{}, tasks: map[string][2]string{}}
}

// apply records what e says about ids and paths.
func (x *remoteIndex) apply(e api.Event) {
	x.mu.Lock()
	defer x.mu.Unlock()
	putProject := func(p wireProject) {
		if p.ID == "" || p.Path == "" {
			return
		}
		if old, ok := x.paths[p.ID]; ok && old != p.Path {
			delete(x.projects, old)
		}
		x.projects[p.Path], x.paths[p.ID] = p.ID, p.Path
	}
	putTask := func(t wireTask) {
		if t.Path != "" && t.Project != "" && t.Name != "" {
			x.tasks[t.Path] = [2]string{t.Project, t.Name}
		}
	}
	switch e.Type {
	case api.EventHello:
		var h api.Hello
		if json.Unmarshal(e.Data, &h) == nil && h.Replay == api.ReplayFull {
			clear(x.projects)
			clear(x.paths)
			clear(x.tasks)
		}
	case api.EventProjectCreated:
		var p wireProject
		if decode(e, &p) {
			putProject(p)
		}
	case api.EventProjectUpdated:
		var d wireProjectUpdated
		if decode(e, &d) {
			putProject(d.Project)
		}
	case api.EventProjectRemoved:
		var d wireProjectRemoved
		if decode(e, &d) {
			delete(x.projects, x.paths[d.ID])
			delete(x.paths, d.ID)
		}
	case api.EventTaskCreated:
		var t wireTask
		if decode(e, &t) {
			putTask(t)
		}
	case api.EventTaskUpdated:
		var d wireTaskUpdated
		if decode(e, &d) {
			putTask(d.Task)
		}
	}
}

// load replaces the index with evs, a refetch.
func (x *remoteIndex) load(evs []api.Event) {
	for _, e := range evs {
		x.apply(e)
	}
}

// project is the id of the work stream at path.
func (x *remoteIndex) project(path string) (string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	id, ok := x.projects[path]
	return id, ok
}

// task is the project id and name of the task file at path.
func (x *remoteIndex) task(path string) (project, name string, ok bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	t, ok := x.tasks[path]
	return t[0], t[1], ok
}
