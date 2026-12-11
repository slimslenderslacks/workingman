package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/router"
	"github.com/slimslenderslacks/work/internal/session"
)

// sessionPromptEnv is a sessions root with one running and one exited
// session, and the post-office store beside it.
func sessionPromptEnv(t *testing.T) (root string, po *postoffice.Store) {
	t.Helper()
	t.Setenv(postoffice.EnvDir, "")
	root = filepath.Join(t.TempDir(), "sessions")
	store := session.Store{Root: root}
	for id, st := range map[string]session.Status{"task-live": session.StatusRunning, "task-done": session.StatusExited} {
		if err := store.Write(session.Session{ID: id, SandboxName: "acp-" + id, Status: st, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	po, err := postoffice.Open(postoffice.DefaultDir(root))
	if err != nil {
		t.Fatal(err)
	}
	return root, po
}

func onlyOpen(t *testing.T, po *postoffice.Store) postoffice.Message {
	t.Helper()
	open, err := po.ListOpen()
	if err != nil || len(open) != 1 {
		t.Fatalf("open messages = %d (err %v), want 1", len(open), err)
	}
	return open[0]
}

func TestParseSessionPromptArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantErr string
		want    sessionPromptArgs
	}{
		{args: []string{"task-a"}, want: sessionPromptArgs{id: "task-a", text: []string{}, expires: postoffice.DefaultSessionPromptExpiry}},
		{args: []string{"--wait", "--expires", "10m", "task-a", "go", "on"}, want: sessionPromptArgs{id: "task-a", text: []string{"go", "on"}, wait: true, expires: 10 * time.Minute}},
		{args: []string{"task-a", "-"}, want: sessionPromptArgs{id: "task-a", text: []string{"-"}, expires: postoffice.DefaultSessionPromptExpiry}},
		{args: nil, wantErr: "session id is required"},
		{args: []string{"../x"}, wantErr: "invalid session id"},
		{args: []string{"--expires", "10s", "task-a"}, wantErr: "outside"},
		{args: []string{"--expires", "720h", "task-a"}, wantErr: "outside"},
		{args: []string{"task-a", "-", "more"}, wantErr: "only text argument"},
		{args: []string{"--bogus", "task-a"}, wantErr: "not defined"},
	} {
		got, err := parseSessionPromptArgs(tc.args, &bytes.Buffer{})
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: err = %v, want %q", tc.args, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.args, err)
			continue
		}
		if got.id != tc.want.id || strings.Join(got.text, "|") != strings.Join(tc.want.text, "|") || got.wait != tc.want.wait || got.expires != tc.want.expires {
			t.Errorf("%q: got %+v, want %+v", tc.args, got, tc.want)
		}
	}
}

func TestPromptText(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		stdin string
		want  string
	}{
		{[]string{"try", "again"}, "ignored", "try again"},
		{[]string{"-"}, "  from stdin\nline two\n", "from stdin\nline two"},
		{nil, "piped", "piped"}, // a non-terminal stdin is read when no text is given
		{nil, "", router.DefaultResumeText},
		{[]string{"-"}, " \n", router.DefaultResumeText},
	} {
		got, err := promptText(tc.args, strings.NewReader(tc.stdin))
		if err != nil || got != tc.want {
			t.Errorf("promptText(%q, %q) = %q, %v; want %q", tc.args, tc.stdin, got, err, tc.want)
		}
	}
	if _, err := promptText([]string{strings.Repeat("x", postoffice.MaxBody+1)}, nil); err == nil {
		t.Error("an over-long prompt was accepted")
	}
}

func TestSessionPromptWritesOperatorMessage(t *testing.T) {
	root, po := sessionPromptEnv(t)
	var out, errb bytes.Buffer
	code := runSession([]string{"prompt", "--sessions-root", root, "--expires", "30m", "task-live", "please", "continue"}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	m := onlyOpen(t, po)
	if m.From != postoffice.OperatorSender || !postoffice.MaySendSessionPrompt(m.From, nil) {
		t.Errorf("from = %+v", m.From)
	}
	if id, ok := m.ToSession(); !ok || id != "task-live" || m.Kind != postoffice.SessionPromptKind {
		t.Errorf("recipient %q kind %q", m.Recipient, m.Kind)
	}
	if m.Body != "please continue" {
		t.Errorf("body = %q", m.Body)
	}
	if d := m.ExpiresAt.Sub(m.CreatedAt); d != 30*time.Minute {
		t.Errorf("expiry = %s", d)
	}
	if !strings.Contains(out.String(), "queued "+m.ID) || !strings.Contains(out.String(), "#"+m.ShortID()) {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestSessionPromptDefaultText(t *testing.T) {
	root, po := sessionPromptEnv(t)
	var out, errb bytes.Buffer
	if code := runSessionPrompt([]string{"--sessions-root", root, "task-live"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if m := onlyOpen(t, po); m.Body != router.DefaultResumeText {
		t.Errorf("body = %q", m.Body)
	}
}

func TestSessionPromptRefusesUnknownAndEndedSessions(t *testing.T) {
	root, po := sessionPromptEnv(t)
	for id, want := range map[string]string{
		"task-nope": `unknown session "task-nope"`,
		"task-done": `session "task-done" has ended (status exited)`,
	} {
		var out, errb bytes.Buffer
		if code := runSessionPrompt([]string{"--sessions-root", root, id}, nil, &out, &errb); code != 1 {
			t.Errorf("%s: exit %d", id, code)
		}
		if !strings.Contains(errb.String(), want) {
			t.Errorf("%s: stderr = %q, want %q", id, errb.String(), want)
		}
	}
	var errb bytes.Buffer
	runSessionPrompt([]string{"--sessions-root", root, "task-nope"}, nil, &bytes.Buffer{}, &errb)
	if !strings.Contains(errb.String(), "live sessions: task-live") {
		t.Errorf("unknown session does not list live ones: %q", errb.String())
	}
	if open, _ := po.ListOpen(); len(open) != 0 {
		t.Fatalf("wrote %d messages", len(open))
	}
}

func TestSessionPromptWait(t *testing.T) {
	old := sessionPromptPoll
	sessionPromptPoll = 5 * time.Millisecond
	t.Cleanup(func() { sessionPromptPoll = old })

	for _, tc := range []struct {
		name     string
		claim    func(id string) postoffice.Resolution
		wantCode int
		wantOut  string
	}{
		{"delivered", postoffice.DeliveredResolution, 0, "delivered to task-live"},
		{"rejected", func(id string) postoffice.Resolution { return postoffice.RejectedResolution(id, "session not live") }, 1, "rejected: session not live"},
		{"expired", func(id string) postoffice.Resolution {
			return postoffice.Resolution{ID: id, Outcome: postoffice.OutcomeExpired}
		}, 1, "expired: session task-live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, po := sessionPromptEnv(t)
			done := make(chan int)
			var out, errb bytes.Buffer
			go func() {
				done <- runSessionPrompt([]string{"--sessions-root", root, "--wait", "task-live"}, nil, &out, &errb)
			}()
			var m postoffice.Message
			deadline := time.Now().Add(5 * time.Second)
			for {
				if open, _ := po.ListOpen(); len(open) == 1 {
					m = open[0]
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no message written")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := po.Claim(tc.claim(m.ID)); err != nil {
				t.Fatal(err)
			}
			select {
			case code := <-done:
				if code != tc.wantCode || !strings.Contains(out.String(), tc.wantOut) {
					t.Errorf("exit %d stdout %q stderr %q; want %d, %q", code, out.String(), errb.String(), tc.wantCode, tc.wantOut)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("--wait did not return")
			}
		})
	}
}

func TestSessionUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := runSession(nil, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "prompt ") {
		t.Errorf("orch session: exit %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	if code := runSession([]string{"bogus"}, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), `unknown subcommand "bogus"`) {
		t.Errorf("orch session bogus: exit %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	if code := runSession([]string{"prompt", "-h"}, nil, &out, &errb); code != 0 || !strings.Contains(errb.String(), "usage: orch session prompt [flags] <session-id> [text...]") {
		t.Errorf("orch session prompt -h: exit %d, stderr %q", code, errb.String())
	}
}
