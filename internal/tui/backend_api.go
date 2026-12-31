package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// APIBackend is the [Backend] of `orch tui --api`: a TUI attached to a
// running daemon over its API socket (or loopback listener), with no files
// of its own to read or write. Reads are the daemon's resource lists and
// then its event stream (GET /events, resumed with Last-Event-ID), applied
// by the event store (events_store.go), so it shows the same
// projects, tasks, live state, sessions and inbox. ACP tabs attach through
// the daemon's session relay (remote_acp.go). Every write is an API call,
// so a refusal is the API's, in its words, exactly as the GUI shows it.
//
// Build it with [NewAPIBackend], which fails fast when the daemon cannot be
// reached or refuses the token.
type APIBackend struct {
	// Client is the API client (Addr and Token set).
	Client *api.Client
	// ReadFiles fills in from the project files what the API's resources
	// leave out (a project's repos, its tasks' ages and dependency reasons),
	// when they are on this machine: a daemon on a unix socket is.
	ReadFiles bool
	// Getenv is the environment the TUI's terminal is detected in, to
	// report to the daemon (backend_api_terminal.go); nil is os.Getenv.
	Getenv func(string) string
	// Warn, when set, is told why reporting the terminal failed. It is
	// called from a background goroutine.
	Warn func(string)

	initial []api.Event
	index   *remoteIndex
	acp     *remoteACP
}

// NewAPIBackend reads the daemon's state over c, which also proves the
// address answers and the token is good. The error says which of those
// failed, naming the address, and points at `orch api token` for a 401.
func NewAPIBackend(ctx context.Context, c *api.Client) (*APIBackend, error) {
	evs, err := remoteRefetch(ctx, c)
	if err != nil {
		return nil, apiOpenError(c.Addr, err)
	}
	b := &APIBackend{
		Client:    c,
		ReadFiles: strings.Contains(c.Addr, "/"),
		initial:   evs,
		index:     newRemoteIndex(),
	}
	b.acp = &remoteACP{
		list: func(ctx context.Context) ([]remoteSession, error) {
			l, err := api.ListSessions[remoteSession](ctx, c, api.SessionQuery{})
			return l.Items, err
		},
		dial:      clientRelayDialer(c),
		retry:     2 * time.Second,
		dismissed: map[string]bool{},
	}
	return b, nil
}

// apiOpenError is why attaching to the daemon at addr failed.
func apiOpenError(addr string, err error) error {
	var se *api.StatusError
	switch {
	case errors.Is(err, api.ErrUnauthorized):
		return fmt.Errorf("the orch daemon at %s refused the API token (401 unauthorized): check the token with `orch api token`, or pass --api-token / --api-token-file", addr)
	case errors.As(err, &se):
		return fmt.Errorf("the orch daemon at %s: %s", addr, api.Message(err))
	}
	return fmt.Errorf("cannot reach the orch daemon API at %s: %w", addr, err)
}

// apiWriteError is a refused or failed write as the status line shows it:
// the API's message verbatim, or for a 401 where to look.
func apiWriteError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, api.ErrUnauthorized) {
		return errors.New("the daemon refused the API token (401 unauthorized); check it with `orch api token`")
	}
	return errors.New(api.Message(err))
}

// errNotOverAPI is a command the API has no equivalent for.
func errNotOverAPI(what string) error {
	return fmt.Errorf("%s is not available over --api", what)
}

// apiRequestTimeout bounds one write. Opening a tab can provision a
// workspace, so it is generous.
const apiRequestTimeout = 2 * time.Minute

// Open starts the event stream, the store and the relay-backed ACP tabs.
func (b *APIBackend) Open(ctx context.Context) Feeds {
	st := newEventStore()
	if b.ReadFiles {
		st.projectFiles = loadProjectView
	}
	storeSessions := make(chan []SessionView, 1)
	wake := make(chan struct{}, 1)
	ef := eventFeeds{
		projects: make(chan []ProjectView, 1),
		sessions: storeSessions,
		inbox:    make(chan []InboxItem, 1),
		wake:     wake,
	}
	acpWake, ixWake := make(chan struct{}, 1), make(chan struct{}, 1)
	go fanOut(ctx, wake, acpWake, ixWake)

	refetch := func(ctx context.Context) ([]api.Event, error) {
		evs, err := remoteRefetch(ctx, b.Client)
		if err == nil {
			b.index.load(evs)
		}
		return evs, err
	}
	reattach := make(chan struct{}, 1)
	go b.reportTerminal(ctx, reattach)
	stream := remoteStream(ctx, b.Client, b.initial, func(e api.Event) {
		b.index.apply(e)
		if isReset(e) {
			select {
			case reattach <- struct{}{}:
			default:
			}
		}
	})
	go runEventStore(ctx, st, stream, refetch, ef, time.Now)
	return Feeds{
		Projects: ef.projects,
		Sessions: b.withInteractive(ctx, storeSessions, ixWake),
		ACP:      b.acp.watch(ctx, acpWake),
		Inbox:    ef.inbox,
		Status:   "attached to the orch daemon at " + b.Client.Addr,
	}
}

// fanOut passes each receive from in on to every out, without blocking.
func fanOut(ctx context.Context, in <-chan struct{}, outs ...chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-in:
			for _, o := range outs {
				select {
				case o <- struct{}{}:
				default:
				}
			}
		}
	}
}

// interactivePoll is how often the sessions pane re-lists the daemon's
// interactive sessions (GET /interactive-sessions), which no event
// announces.
const interactivePoll = 2 * time.Second

// wireInteractive is an interactive-session resource (the daemon's
// InteractiveSession).
type wireInteractive struct {
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	Sandbox    string    `json:"sandbox"`
	WorkStream string    `json:"work_stream"`
	Task       string    `json:"task"`
	Harness    string    `json:"harness"`
	Model      string    `json:"model"`
	Cwd        string    `json:"cwd"`
	Mounts     []string  `json:"mounts"`
	MCPs       []string  `json:"mcps"`
	StartedAt  time.Time `json:"started_at"`
	Status     string    `json:"status"`
}

// interactiveView is the sessions pane's row for an interactive session,
// as the daemon's own session feed has it.
func interactiveView(s wireInteractive) SessionView {
	project := s.WorkStream
	if project == "" {
		project = s.Kind
	}
	mounts := slices.Clone(s.Mounts)
	// The first mount is the working directory.
	if i := slices.Index(mounts, s.Cwd); i > 0 {
		mounts = append([]string{s.Cwd}, slices.Delete(mounts, i, i+1)...)
	}
	return SessionView{
		ID:          "interactive:" + s.Name,
		AgentName:   "interactive",
		Project:     project,
		TabName:     s.Name,
		Status:      s.Status,
		StartedAt:   s.StartedAt,
		TaskName:    s.Task,
		SandboxName: s.Sandbox,
		Harness:     s.Harness,
		Model:       s.Model,
		Mounts:      mounts,
		MCPs:        s.MCPs,
		Terminal:    true,
	}
}

// withInteractive is the sessions feed: the store's sessions followed by
// the daemon's interactive sessions, which the event stream does not carry,
// re-listed on wake and every interactivePoll.
func (b *APIBackend) withInteractive(ctx context.Context, in <-chan []SessionView, wake <-chan struct{}) <-chan []SessionView {
	out := make(chan []SessionView, 1)
	go func() {
		defer close(out)
		var stored, ix []SessionView
		have := false
		list := func() bool {
			l, err := api.ListInteractiveSessions[wireInteractive](ctx, b.Client)
			if err != nil {
				return false
			}
			next := make([]SessionView, 0, len(l.Items))
			for _, s := range l.Items {
				next = append(next, interactiveView(s))
			}
			changed := !slices.EqualFunc(next, ix, sameSessionView)
			ix = next
			return changed
		}
		list()
		tick := time.NewTicker(interactivePoll)
		defer tick.Stop()
		emit := func() {
			if have {
				offer(out, append(slices.Clone(stored), ix...))
			}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case s, ok := <-in:
				if !ok {
					return
				}
				stored, have = s, true
				emit()
			case <-wake:
				if list() {
					emit()
				}
			case <-tick.C:
				if list() {
					emit()
				}
			}
		}
	}()
	return out
}

func sameSessionView(a, b SessionView) bool {
	return a.ID == b.ID && a.Status == b.Status && a.StartedAt.Equal(b.StartedAt) && a.SandboxName == b.SandboxName &&
		a.Harness == b.Harness && a.Model == b.Model && slices.Equal(a.Mounts, b.Mounts) && slices.Equal(a.MCPs, b.MCPs)
}

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

// projectID is the API id of the work stream at path.
func (b *APIBackend) projectID(path string) (string, error) {
	if id, ok := b.index.project(path); ok {
		return id, nil
	}
	return "", fmt.Errorf("the daemon does not know the work stream %s", projectDisplayName(path))
}

// projectAction runs action on the work stream at path. The If-Match the
// state-changing actions need is "*": the TUI acts on what it shows, as
// its file writes always have, and the daemon still refuses what its
// guards refuse.
func (b *APIBackend) projectAction(path, action string, req api.ProjectActionRequest) (api.WriteResponse, error) {
	id, err := b.projectID(path)
	if err != nil {
		return api.WriteResponse{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), apiRequestTimeout)
	defer cancel()
	opts := api.WriteOptions{}
	if api.IfMatchRequired(action) {
		opts.IfMatch = "*"
	}
	res, err := b.Client.ProjectAction(ctx, id, action, req, opts)
	return res, apiWriteError(err)
}

func (b *APIBackend) simpleAction(path, action string) (string, error) {
	_, err := b.projectAction(path, action, api.ProjectActionRequest{})
	return projectDisplayName(path), err
}

// Stop is POST /projects/{id}/actions/stop.
func (b *APIBackend) Stop(p string) (string, error) { return b.simpleAction(p, api.ActionStop) }

// Start is POST /projects/{id}/actions/start.
func (b *APIBackend) Start(p string) (string, error) { return b.simpleAction(p, api.ActionStart) }

// SummonWolf is POST /projects/{id}/actions/wolf.
func (b *APIBackend) SummonWolf(p string) (string, error) { return b.simpleAction(p, api.ActionWolf) }

// Cleanup is POST /projects/{id}/actions/cleanup.
func (b *APIBackend) Cleanup(p string) (string, error) { return b.simpleAction(p, api.ActionCleanup) }

// Merge is POST /projects/{id}/actions/merge.
func (b *APIBackend) Merge(p string) (string, error) { return b.simpleAction(p, actionMerge) }

// actionMerge is the project action behind :merge. It is not yet among the
// api package's Action constants.
const actionMerge = "merge"

// Hide is POST /projects/{id}/actions/hide.
func (b *APIBackend) Hide(p string) (string, error) { return b.simpleAction(p, api.ActionHide) }

// Show is POST /projects/{id}/actions/show.
func (b *APIBackend) Show(p string) (string, error) { return b.simpleAction(p, api.ActionShow) }

// Review is POST /projects/{id}/actions/review; its mode says whether it
// only kicked a review already on.
func (b *APIBackend) Review(p string) (string, bool, error) {
	res, err := b.projectAction(p, api.ActionReview, api.ProjectActionRequest{})
	if err != nil {
		return projectDisplayName(p), false, err
	}
	var body struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal(res.Body, &body)
	return projectDisplayName(p), body.Mode == "kick", nil
}

// Claim answers (POST /messages/{id}/answer) or dismisses (POST
// /messages/{id}/dismiss) a message. A claim that lost, or any other
// refusal, comes back as the API's message.
func (b *APIBackend) Claim(r postoffice.Resolution) (postoffice.Resolution, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiRequestTimeout)
	defer cancel()
	var err error
	switch r.Outcome {
	case postoffice.OutcomeAnswered:
		req := api.AnswerRequest{Response: r.Response}
		if r.Option != "" {
			req = api.AnswerRequest{Option: r.Option}
		}
		_, err = b.Client.AnswerMessage(ctx, r.ID, req)
	case postoffice.OutcomeDismissed:
		_, err = b.Client.DismissMessage(ctx, r.ID)
	default:
		return postoffice.Resolution{}, fmt.Errorf("a %s claim is not available over --api", r.Outcome)
	}
	if err != nil {
		return postoffice.Resolution{}, apiWriteError(err)
	}
	if r.At.IsZero() {
		r.At = time.Now()
	}
	// The daemon records the claim as the GUI's: the API is the channel.
	r.Responder = &postoffice.Responder{Kind: postoffice.ResponderOperator, Via: postoffice.ViaGUI}
	return r, nil
}

// RemoveSession drops a dead session's tab. The daemon owns the session's
// directory, so nothing is deleted; the tab is just not shown again.
func (b *APIBackend) RemoveSession(id string) error {
	b.acp.dismiss(id)
	return nil
}

// SendACP queues text for the session's relay attachment.
func (b *APIBackend) SendACP(id, text string) error { return acpInputs.Send(id, text) }

// Launcher opens tabs through the daemon: :session, :orch and :workspace
// become the open-session and open-shell actions, in the daemon's
// terminal.
func (b *APIBackend) Launcher() InteractiveLauncher { return apiLauncher{b} }

// apiLauncher is the API backend's [InteractiveLauncher], and its
// [InteractiveManager], [AgentUnsummoner] and [ConciergeSummoner].
type apiLauncher struct{ b *APIBackend }

// hostTab is a host tab action's response (the daemon's HostTabResult).
type hostTab struct {
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	AlreadyOpen bool   `json:"already_open"`
	FocusError  string `json:"focus_error"`
	Note        string `json:"note"`
}

// tabResult turns a host tab action's reply into what a launcher returns:
// the tab's name, and a *terminal.AlreadyOpenError when it was open
// already. err is already the API's message (apiWriteError).
func tabResult(res api.WriteResponse, err error, title string) (string, error) {
	if err != nil {
		return "", err
	}
	var t hostTab
	_ = json.Unmarshal(res.Body, &t)
	if !t.AlreadyOpen {
		return t.Target, nil
	}
	if _, after, ok := strings.Cut(t.Note, " tab for "); ok {
		if name, _, ok := strings.Cut(after, " is already open"); ok {
			title = name
		}
	}
	already := &terminal.AlreadyOpenError{Name: t.Target, Title: title}
	if t.FocusError != "" {
		already.FocusErr = errors.New(t.FocusError)
	}
	return t.Target, already
}

func (l apiLauncher) projectTab(path, action, where string) (string, error) {
	res, err := l.b.projectAction(path, action, api.ProjectActionRequest{Where: where})
	return tabResult(res, err, projectDisplayName(path))
}

func (l apiLauncher) taskTab(projectPath, taskPath, action string) (string, error) {
	id, name, ok := l.b.index.task(taskPath)
	if !ok {
		return "", fmt.Errorf("the daemon does not know the task %s", taskPath)
	}
	ctx, cancel := context.WithTimeout(context.Background(), apiRequestTimeout)
	defer cancel()
	res, err := l.b.Client.TaskAction(ctx, id, name, action, api.TaskActionRequest{}, api.WriteOptions{})
	return tabResult(res, apiWriteError(err), projectDisplayName(projectPath))
}

// OpenSession is the project's open-session action.
func (l apiLauncher) OpenSession(_ context.Context, path string) (string, error) {
	return l.projectTab(path, api.ActionOpenSession, "")
}

// OpenOrchDir is the project's open-shell action in its orch directory.
func (l apiLauncher) OpenOrchDir(_ context.Context, path string) (string, error) {
	return l.projectTab(path, api.ActionOpenShell, api.ShellOrch)
}

// OpenIntake is the project's open-shell action with the intake editor.
func (l apiLauncher) OpenIntake(_ context.Context, path string) (string, error) {
	return l.projectTab(path, api.ActionOpenShell, api.ShellIntake)
}

// OpenWorkspaceDir is the project's open-shell action in its workspace.
func (l apiLauncher) OpenWorkspaceDir(_ context.Context, path string) (string, error) {
	return l.projectTab(path, api.ActionOpenShell, api.ShellWorkspace)
}

// The detail pane's git section is off without a WorkspaceResolver, so
// losing this method would hide it silently.
var _ WorkspaceResolver = apiLauncher{}

// WorkspaceDir is GET /projects/{id}'s workspace_dir, which makes the
// launcher a [WorkspaceResolver] for the detail pane's git summary. The
// daemon runs on this host, so the TUI runs git in that directory itself.
func (l apiLauncher) WorkspaceDir(ctx context.Context, path string) (string, error) {
	id, err := l.b.projectID(path)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	var det struct {
		WorkspaceDir string `json:"workspace_dir"`
	}
	if err := l.b.Client.Get(ctx, api.Prefix+"/projects/"+url.PathEscape(id), &det); err != nil {
		return "", err
	}
	if det.WorkspaceDir == "" {
		return "", fmt.Errorf("the daemon resolves no workspace for %s", projectDisplayName(path))
	}
	return det.WorkspaceDir, nil
}

// OpenTaskWorktreeDir is the task's open-shell action.
func (l apiLauncher) OpenTaskWorktreeDir(_ context.Context, projectPath, taskPath string) (string, error) {
	return l.taskTab(projectPath, taskPath, api.ActionOpenShell)
}

// OpenTaskSession is the task's open-session action.
func (l apiLauncher) OpenTaskSession(_ context.Context, projectPath, taskPath string) (string, error) {
	return l.taskTab(projectPath, taskPath, api.ActionOpenSession)
}

// RestartSession is POST /interactive-sessions/{name}/restart.
func (l apiLauncher) RestartSession(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	res, err := l.b.Client.RestartInteractive(ctx, name)
	return tabResult(res, apiWriteError(err), name)
}

// DeleteSession is DELETE /interactive-sessions/{name}.
func (l apiLauncher) DeleteSession(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	_, err := l.b.Client.DeleteInteractive(ctx, name)
	return apiWriteError(err)
}

// UnsummonAgent is POST /agents/{who}/unsummon.
func (l apiLauncher) UnsummonAgent(ctx context.Context, who string) error {
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	_, err := l.b.Client.UnsummonAgent(ctx, who)
	return apiWriteError(err)
}

// SummonConcierge is POST /agents/concierge/summon. The concierge's tab then
// arrives like any other ACP session, through the session relay.
func (l apiLauncher) SummonConcierge(ctx context.Context) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	res, err := l.b.Client.SummonAgent(ctx, "concierge")
	if err := apiWriteError(err); err != nil {
		return "", false, err
	}
	var body struct {
		Session  string `json:"session"`
		Existing bool   `json:"existing"`
	}
	if err := json.Unmarshal(res.Body, &body); err != nil || body.Session == "" {
		return "", false, fmt.Errorf("the daemon's summon reply names no session: %s", strings.TrimSpace(string(res.Body)))
	}
	return body.Session, body.Existing, nil
}
