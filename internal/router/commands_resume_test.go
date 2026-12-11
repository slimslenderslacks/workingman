package router

import (
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
)

// liveSource adds the LiveSessions capability to fakeSource.
type liveSource struct {
	*fakeSource
	ids []string
}

func (s liveSource) LiveSessionIDs() []string { return s.ids }

func newResumeHarness(t *testing.T, ids ...string) (*harness, *postoffice.Store) {
	t.Helper()
	old := resumePollEvery
	resumePollEvery = 5 * time.Millisecond
	t.Cleanup(func() { resumePollEvery = old })
	s, err := postoffice.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *Config) {
		c.PostOffice = s
		c.Source = liveSource{fakeSource: c.Source.(*fakeSource), ids: ids}
	})
	return h, s
}

// onlySessionPrompt returns the one open message in the store.
func onlySessionPrompt(t *testing.T, s *postoffice.Store) postoffice.Message {
	t.Helper()
	var open []postoffice.Message
	eventually(t, "the session prompt", func() bool {
		var err error
		open, err = s.ListOpen()
		return err == nil && len(open) > 0
	})
	if len(open) != 1 {
		t.Fatalf("open messages = %d, want 1", len(open))
	}
	return open[0]
}

func TestResumeWritesOperatorSessionPrompt(t *testing.T) {
	h, s := newResumeHarness(t, "task-build-gdoc-sync-tool", "wolf-x-1")
	h.say("/resume task-build-gdoc-sync-tool")
	got := h.wait(1)[0]
	m := onlySessionPrompt(t, s)
	contains(t, got, "Queued #"+m.ShortID()+" for task-build-gdoc-sync-tool")
	contains(t, got, m.ID)

	if m.From != postoffice.OperatorSender || !postoffice.MaySendSessionPrompt(m.From, nil) {
		t.Errorf("from = %+v, want the operator", m.From)
	}
	if id, ok := m.ToSession(); !ok || id != "task-build-gdoc-sync-tool" {
		t.Errorf("recipient = %q", m.Recipient)
	}
	if m.Kind != postoffice.SessionPromptKind || m.Body != DefaultResumeText {
		t.Errorf("kind %q body %q", m.Kind, m.Body)
	}
	contains(t, m.Subject, "via "+chanNm)
	if d := m.ExpiresAt.Sub(m.CreatedAt); d != postoffice.DefaultSessionPromptExpiry {
		t.Errorf("expiry = %s", d)
	}
	contains(t, h.audit.all(), "router_resume_queued")
	if n := len(h.agentFake().Asks()); n != 0 {
		t.Fatalf("/resume reached the agent (%d asks)", n)
	}
}

func TestResumeWithTextAndOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  func(id string) postoffice.Resolution
		want string
	}{
		{"delivered", postoffice.DeliveredResolution, "✅ #"},
		{"rejected", func(id string) postoffice.Resolution { return postoffice.RejectedResolution(id, "session not live") }, "was rejected: session not live."},
		{"expired", func(id string) postoffice.Resolution {
			return postoffice.Resolution{ID: id, Outcome: postoffice.OutcomeExpired}
		}, "expired before the session was idle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := newResumeHarness(t, "task-a")
			h.say("/resume task-a  try the build again, then report")
			h.wait(1)
			m := onlySessionPrompt(t, s)
			if m.Body != "try the build again, then report" {
				t.Errorf("body = %q", m.Body)
			}
			if _, err := s.Claim(tc.res(m.ID)); err != nil {
				t.Fatal(err)
			}
			got := h.wait(2)[1]
			contains(t, got, tc.want)
			contains(t, got, m.ShortID())
		})
	}
}

func TestResumeRejectsBadAndUnknownSessions(t *testing.T) {
	h, s := newResumeHarness(t, "task-b", "task-a")
	h.say("/resume")
	h.say("/resume task-nope")
	h.say("/resume ../etc")
	got := h.wait(3)
	contains(t, got[0], "Usage: /resume <session-id> [text]")
	contains(t, got[0], "Live sessions: task-a, task-b.")
	contains(t, got[1], `No live session "task-nope". Live sessions: task-a, task-b.`)
	contains(t, got[2], "is not a session id")
	if open, _ := s.ListOpen(); len(open) != 0 {
		t.Fatalf("wrote %d messages", len(open))
	}
}

func TestResumeWithoutPostOfficeOrSessionList(t *testing.T) {
	h := newHarness(t, nil) // no PostOffice, Source without LiveSessions
	h.say("/resume task-a")
	contains(t, h.wait(1)[0], "post-office isn't available")

	// Without LiveSessions the id is not checked here; the daemon rejects it.
	s, err := postoffice.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h2 := newHarness(t, func(c *Config) { c.PostOffice = s })
	h2.say("/resume task-anything")
	contains(t, h2.wait(1)[0], "Queued #")
}

func TestHelpListsResume(t *testing.T) {
	if !strings.Contains(helpText, "/resume <session-id> [text]") {
		t.Fatal("helpText does not mention /resume")
	}
}
