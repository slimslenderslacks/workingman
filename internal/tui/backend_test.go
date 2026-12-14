package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// fakeBackend is a Backend with hand-fed feeds that records every write and
// refuses them all with refuse when it is set, the way a remote backend
// passes on an API refusal.
type fakeBackend struct {
	projects chan []ProjectView
	sessions chan []SessionView
	acp      chan acpTabEvent
	inbox    chan []InboxItem
	status   string
	launcher InteractiveLauncher

	refuse  error
	opened  int
	calls   []string // "stop <path>", "claim <id> <outcome>", "send <id> <text>", ...
	removed []string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		projects: make(chan []ProjectView, 1),
		sessions: make(chan []SessionView, 1),
		acp:      make(chan acpTabEvent, 1),
		inbox:    make(chan []InboxItem, 1),
	}
}

func (b *fakeBackend) Open(context.Context) Feeds {
	b.opened++
	return Feeds{Projects: b.projects, Sessions: b.sessions, ACP: b.acp, Inbox: b.inbox, Status: b.status}
}

func (b *fakeBackend) act(verb, path string) (string, error) {
	b.calls = append(b.calls, verb+" "+path)
	if b.refuse != nil {
		return "", b.refuse
	}
	return "widget", nil
}

func (b *fakeBackend) Stop(p string) (string, error)       { return b.act("stop", p) }
func (b *fakeBackend) Start(p string) (string, error)      { return b.act("start", p) }
func (b *fakeBackend) SummonWolf(p string) (string, error) { return b.act("wolf", p) }
func (b *fakeBackend) Review(p string) (string, bool, error) {
	name, err := b.act("review", p)
	return name, false, err
}
func (b *fakeBackend) Cleanup(p string) (string, error) { return b.act("cleanup", p) }
func (b *fakeBackend) Hide(p string) (string, error)    { return b.act("hide", p) }
func (b *fakeBackend) Show(p string) (string, error)    { return b.act("show", p) }

func (b *fakeBackend) Claim(r postoffice.Resolution) (postoffice.Resolution, error) {
	b.calls = append(b.calls, "claim "+r.ID+" "+string(r.Outcome))
	if b.refuse != nil {
		return postoffice.Resolution{}, b.refuse
	}
	return r, nil
}

func (b *fakeBackend) RemoveSession(id string) error {
	b.removed = append(b.removed, id)
	return b.refuse
}

func (b *fakeBackend) SendACP(id, text string) error {
	b.calls = append(b.calls, "send "+id+" "+text)
	return b.refuse
}

func (b *fakeBackend) Launcher() InteractiveLauncher { return b.launcher }

// deliver runs cmd, a feed's wait command, and applies the message it
// returns, as the bubbletea runtime would.
func deliver(t *testing.T, m model, cmd tea.Cmd) model {
	t.Helper()
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		step, _ := m.Update(msg)
		return step.(model)
	case <-time.After(5 * time.Second):
		t.Fatal("feed delivered nothing")
		return m
	}
}

// TestBackendFeedsDriveModel: every pane is fed from the backend's feeds,
// and its startup status reaches the status line.
func TestBackendFeedsDriveModel(t *testing.T) {
	b := newFakeBackend()
	b.status = "inbox unavailable: boom"
	launcher := &fakeInteractive{}
	b.launcher = launcher
	m := newBackendModel(context.Background(), b, &fakeAttacher{})
	if b.opened != 1 {
		t.Fatalf("Open called %d times, want 1", b.opened)
	}
	if m.statusMsg != b.status {
		t.Errorf("statusMsg = %q, want the backend's %q", m.statusMsg, b.status)
	}
	if m.interactive != launcher {
		t.Error("model's launcher is not the backend's")
	}
	if m.Init() == nil {
		t.Fatal("Init started no feed")
	}

	path := "/roots/widget/project.yaml"
	b.projects <- []ProjectView{{Name: "widget", Path: path, Status: project.StatusWorking}}
	m = deliver(t, m, waitForProjects(m.projCh))
	if len(m.projects) != 1 || m.projSel != path {
		t.Fatalf("projects = %+v (sel %q), want the fed snapshot", m.projects, m.projSel)
	}

	b.sessions <- []SessionView{{ID: path, AgentName: "task", TaskName: "a"}}
	m = deliver(t, m, waitForSessions(m.sessCh))
	if !m.sessLoaded || len(m.sessions) != 1 {
		t.Fatalf("sessions = %+v, want the fed snapshot", m.sessions)
	}

	b.acp <- acpTabEvent{kind: acpTabAdded, id: "task-a", title: "task-a", interactive: true}
	m = deliver(t, m, waitForACP(m.acpCh))
	if m.acp.indexOf("task-a") < 0 {
		t.Fatal("ACP tab from the backend's feed not shown")
	}

	req := newInboxMsg(t, postoffice.Draft{Kind: postoffice.KindRequest, Body: "Which bucket?"})
	b.inbox <- []InboxItem{{Message: req}}
	m = deliver(t, m, waitForInbox(m.inboxCh))
	if len(m.inbox) != 1 || m.inbox[0].Message.ID != req.ID {
		t.Fatalf("inbox = %+v, want the fed message", m.inbox)
	}

	// Typing into a conversational tab and dismissing a dead one go to the
	// backend too.
	if err := m.acpSend("task-a", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := m.acpRemove("task-a"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(b.calls, ";"); got != "send task-a hello" || len(b.removed) != 1 {
		t.Errorf("calls = %q removed = %v, want the send and the removal", got, b.removed)
	}
}

// TestBackendRefusedWriteShowsMessage: a write the backend refuses puts its
// message, verbatim, on the status line (or the inbox reply line), and the
// write went to the backend rather than to any file.
func TestBackendRefusedWriteShowsMessage(t *testing.T) {
	b := newFakeBackend()
	m := newBackendModel(context.Background(), b, &fakeAttacher{})
	path := "/roots/widget/project.yaml"
	m.projects = []ProjectView{{Name: "widget", Path: path, Status: project.StatusWorking}}
	m.projSel = path

	step, _ := m.dispatchProjectCommand("stop")
	m = step.(model)
	if m.statusMsg != "stopped widget" {
		t.Errorf("accepted stop: statusMsg = %q", m.statusMsg)
	}

	b.refuse = errors.New("review only on idle or done work streams (status: working)")
	step, _ = m.dispatchProjectCommand("review")
	m = step.(model)
	if want := "review: " + b.refuse.Error(); m.statusMsg != want {
		t.Errorf("refused review: statusMsg = %q, want %q", m.statusMsg, want)
	}
	if got := strings.Join(b.calls, ";"); got != "stop "+path+";review "+path {
		t.Errorf("calls = %q", got)
	}

	b.calls = nil
	b.refuse = errors.New("message m_1 is addressed to step-up")
	req := newInboxMsg(t, postoffice.Draft{Kind: postoffice.KindRequest, Body: "Which bucket?"})
	m.inbox = []InboxItem{{Message: req}}
	m = m.claimInbox(m.inbox[0], postoffice.Resolution{Outcome: postoffice.OutcomeAnswered, Response: "b"})
	if m.inboxErr != b.refuse.Error() {
		t.Errorf("refused claim: inboxErr = %q, want %q", m.inboxErr, b.refuse.Error())
	}
	if got := strings.Join(b.calls, ";"); got != "claim "+req.ID+" answered" {
		t.Errorf("calls = %q, want the claim", got)
	}
}

// TestFileBackendFeeds: the file backend opens a poller only for the sources
// it is given, and without a post-office store its Claim refuses.
func TestFileBackendFeeds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := NewFileBackend(nil, nil, "", "", nil).Open(ctx)
	if f.Projects != nil || f.Sessions != nil || f.ACP != nil || f.Inbox != nil || f.Status != "" {
		t.Errorf("empty file backend opened feeds: %+v", f)
	}

	sess := make(chan []SessionView)
	b := NewFileBackend([]string{t.TempDir()}, sess, "", t.TempDir(), nil)
	f = b.Open(ctx)
	if f.Projects == nil || f.Sessions != (<-chan []SessionView)(sess) || f.Inbox == nil {
		t.Errorf("file backend feeds = %+v, want projects, the session feed and the inbox", f)
	}
	if _, err := NewFileBackend(nil, nil, "", "", nil).Claim(postoffice.Resolution{ID: "x"}); !errors.Is(err, errNoPostOffice) {
		t.Errorf("Claim without a store = %v, want errNoPostOffice", err)
	}
	if b.Launcher() != nil {
		t.Error("nil launcher came back non-nil")
	}
}

// TestLiveStateRendering: the Live fields show on the project card, the
// detail pane, the Tasks pane row and the task viewer, and render nothing
// when empty.
func TestLiveStateRendering(t *testing.T) {
	tk := TaskView{Name: "fix-ci", Status: task.StatusRunning, Path: "/p/tasks/fix-ci.yaml"}
	v := ProjectView{Name: "widget", Path: "/p/project.yaml", Status: project.StatusWorking, Tasks: []TaskView{tk}}

	if got := renderProjectCardExtra(v); got != "" {
		t.Errorf("card extra without live = %q, want blank", got)
	}
	if strings.Contains(ansi.Strip(renderProjectDetailBody(v, 80, nil)), "live:") {
		t.Error("detail pane shows a live line with no live state")
	}

	v.Live = []LiveState{{State: LiveDeferred, Detail: "overlap: b"}, {State: LiveReviewPoll, Detail: "@every 2m"}}
	v.Tasks[0].Live = []LiveState{{State: LiveIntegrating}}
	v.CronActive, v.Cron = true, "@every 1h"
	want := "deferred: overlap: b · review_poll: @every 2m"
	if got := renderProjectCardExtra(v); got != want+" · cron: @every 1h" {
		t.Errorf("card extra = %q", got)
	}
	detail := ansi.Strip(renderProjectDetailBody(v, 200, nil))
	if !strings.Contains(detail, "live: "+want) {
		t.Errorf("detail pane lacks the project's live state:\n%s", detail)
	}
	if !strings.Contains(detail, "fix-ci  running  · integrating") {
		t.Errorf("detail pane task row lacks the task's live state:\n%s", detail)
	}
	viewer := ansi.Strip(strings.Join(taskViewFormatted(v.Tasks[0], v.Tasks, 120, time.Now()), "\n"))
	if !strings.Contains(viewer, "integrating") {
		t.Errorf("task viewer lacks the live state:\n%s", viewer)
	}
	row := ansi.Strip(renderTaskRow(v.Tasks[0], taskColumns{status: 10}, taskRowPlain, 0, ""))
	if !strings.Contains(row, "· integrating") {
		t.Errorf("task row = %q, want the live state", row)
	}
}
