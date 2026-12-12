package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/router"
	"github.com/slimslenderslacks/work/internal/session"
)

const sessionUsage = `usage: orch session <subcommand>

subcommands:
  prompt   send a prompt into a live agent session (e.g. "please continue" to one stalled after an API error)

Run "orch session <subcommand> -h" for a subcommand's flags.
`

// runSession implements `orch session <subcommand>`.
func runSession(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, sessionUsage)
		return 2
	}
	switch args[0] {
	case "prompt":
		return runSessionPrompt(args[1:], stdin, stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, sessionUsage)
		return 0
	}
	fmt.Fprintf(stderr, "orch session: unknown subcommand %q\n\n%s", args[0], sessionUsage)
	return 2
}

// sessionPromptPoll is how often --wait looks for the outcome; tests shorten it.
var sessionPromptPoll = 500 * time.Millisecond

// sessionPromptArgs is a parsed `orch session prompt` command line.
type sessionPromptArgs struct {
	sessionsRoot string
	id           string
	text         []string // the text arguments; nil, or ["-"], reads stdin
	wait         bool
	expires      time.Duration
}

// parseSessionPromptArgs parses `orch session prompt [flags] <session-id>
// [text...]`. It reports usage errors; whether the session exists is
// checked later.
func parseSessionPromptArgs(args []string, stderr io.Writer) (sessionPromptArgs, error) {
	var a sessionPromptArgs
	fset := flag.NewFlagSet("orch session prompt", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprintf(stderr, `usage: orch session prompt [flags] <session-id> [text...]

Sends text, as the operator, into the live agent session <session-id> (e.g.
task-build-gdoc-sync-tool; see "orch status") through post-office. The daemon
delivers it as a new session/prompt turn when the session is next idle between
turns. Text comes from the arguments, else from stdin ("-", or no text with
stdin not a terminal); with none at all it is %q.

flags:
`, router.DefaultResumeText)
		fset.PrintDefaults()
	}
	fset.StringVar(&a.sessionsRoot, "sessions-root", "", "sessions root the session and post-office directories sit in or beside (default ~/.workingman/sessions; $"+postoffice.EnvDir+" overrides the post-office store)")
	fset.BoolVar(&a.wait, "wait", false, "wait for the outcome (delivered, rejected or expired); exit 1 unless delivered")
	fset.DurationVar(&a.expires, "expires", postoffice.DefaultSessionPromptExpiry, fmt.Sprintf("how long the prompt waits for the session to be idle before it expires (%s to %s)", postoffice.MinExpiry, postoffice.MaxExpiry))
	if err := fset.Parse(args); err != nil {
		return a, err
	}
	if fset.NArg() == 0 {
		fset.Usage()
		return a, errors.New("a session id is required")
	}
	a.id, a.text = fset.Arg(0), fset.Args()[1:]
	if err := postoffice.ValidSessionID(a.id); err != nil {
		return a, err
	}
	if a.expires < postoffice.MinExpiry || a.expires > postoffice.MaxExpiry {
		return a, fmt.Errorf("--expires %s is outside %s to %s", a.expires, postoffice.MinExpiry, postoffice.MaxExpiry)
	}
	if len(a.text) > 1 && slices.Contains(a.text, "-") {
		return a, errors.New(`"-" (read stdin) must be the only text argument`)
	}
	return a, nil
}

// promptText resolves the prompt's text: the arguments joined by spaces, else
// stdin when asked for ("-") or when it is not a terminal, else (or when
// that is blank) router.DefaultResumeText.
func promptText(args []string, stdin io.Reader) (string, error) {
	fromStdin := len(args) == 1 && args[0] == "-"
	if len(args) == 0 {
		fromStdin = stdin != nil && !isTerminal(stdin)
	}
	text := strings.Join(args, " ")
	if fromStdin {
		data, err := io.ReadAll(io.LimitReader(stdin, postoffice.MaxBody+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		text = string(data)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		text = router.DefaultResumeText
	}
	if len(text) > postoffice.MaxBody {
		return "", fmt.Errorf("the prompt is longer than %d bytes", postoffice.MaxBody)
	}
	return text, nil
}

// isTerminal reports whether r is a character device (an interactive stdin).
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// checkSessionLive reports a clear error when session id is unknown under
// the sessions store or has already ended. The daemon re-checks liveness at
// delivery; this catches typos before anything is queued.
func checkSessionLive(store session.Store, id string) error {
	s, err := store.Read(id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		msg := fmt.Sprintf("unknown session %q (no %s)", id, store.Path(id))
		if live := liveSessionIDsIn(store); len(live) > 0 {
			msg += "; live sessions: " + strings.Join(live, ", ")
		}
		return errors.New(msg)
	case err != nil:
		return err
	case s.Status == session.StatusExited || s.Status == session.StatusFailed:
		return fmt.Errorf("session %q has ended (status %s); only live sessions take prompts", id, s.Status)
	}
	return nil
}

// liveSessionIDsIn lists the starting or running sessions in store.
func liveSessionIDsIn(store session.Store) []string {
	all, err := store.List()
	if err != nil {
		return nil
	}
	var ids []string
	for _, s := range all {
		if s.Status == session.StatusRunning || s.Status == session.StatusStarting {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// newOperatorSessionPrompt builds the post-office record for a prompt from
// the operator to session id.
func newOperatorSessionPrompt(id, text string, expires time.Duration, now time.Time) (postoffice.Message, error) {
	return postoffice.NewMessage(postoffice.Draft{
		Kind:      postoffice.SessionPromptKind,
		From:      postoffice.OperatorSender,
		Recipient: postoffice.SessionRecipient(id),
		Subject:   "Prompt from the operator (via orch session prompt)",
		Body:      text,
		ExpiresIn: expires,
	}, now)
}

// runSessionPrompt implements `orch session prompt`.
func runSessionPrompt(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a, err := parseSessionPromptArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 2
	}
	store, err := session.NewStore(a.sessionsRoot)
	if err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 1
	}
	if err := checkSessionLive(store, a.id); err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 1
	}
	text, err := promptText(a.text, stdin)
	if err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 2
	}
	po, err := postoffice.Open(postoffice.DefaultDir(store.Root))
	if err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 1
	}
	m, err := newOperatorSessionPrompt(a.id, text, a.expires, time.Now())
	if err == nil {
		err = po.Put(m)
	}
	if err != nil {
		fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "queued %s (#%s) for session %s; the daemon delivers it when the session is idle between turns (expires %s)\n",
		m.ID, m.ShortID(), a.id, m.ExpiresAt.Local().Format(time.DateTime))
	if !a.wait {
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := waitSessionPrompt(ctx, po, m)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "orch session prompt: stopped waiting; %s stays queued\n", m.ID)
		} else {
			fmt.Fprintf(stderr, "orch session prompt: %v\n", err)
		}
		return 1
	}
	switch res.Outcome {
	case postoffice.OutcomeDelivered:
		fmt.Fprintf(stdout, "delivered to %s\n", a.id)
		return 0
	case postoffice.OutcomeRejected:
		fmt.Fprintf(stdout, "rejected: %s\n", res.Reason)
	case postoffice.OutcomeExpired:
		fmt.Fprintf(stdout, "expired: session %s was not idle before %s\n", a.id, m.ExpiresAt.Local().Format(time.DateTime))
	default:
		fmt.Fprintf(stdout, "%s\n", res.Outcome)
	}
	return 1
}

// waitSessionPrompt polls the store until session prompt m has an outcome.
// An expired prompt nobody has claimed (post-office not running) counts as
// expired.
func waitSessionPrompt(ctx context.Context, po *postoffice.Store, m postoffice.Message) (postoffice.Resolution, error) {
	t := time.NewTicker(sessionPromptPoll)
	defer t.Stop()
	for {
		_, res, err := po.Lookup(m.ID)
		switch {
		case err != nil:
			return postoffice.Resolution{}, err
		case res != nil:
			return *res, nil
		case m.Expired(time.Now()):
			return postoffice.Resolution{ID: m.ID, Outcome: postoffice.OutcomeExpired}, nil
		}
		select {
		case <-ctx.Done():
			return postoffice.Resolution{}, ctx.Err()
		case <-t.C:
		}
	}
}

// LiveSessionIDs lists the daemon's tracked ACP sessions, the ones it
// delivers session prompts to, for the router's /resume (router.LiveSessions).
func (s daemonSource) LiveSessionIDs() []string {
	var ids []string
	for _, info := range s.d.ListSessions() {
		if info.SandboxName != "" && postoffice.ValidSessionID(info.TabName) == nil {
			ids = append(ids, info.TabName)
		}
	}
	return ids
}
