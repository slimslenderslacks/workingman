package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/daemon"
)

// promptsReloadTimeout bounds the call to the daemon's API.
const promptsReloadTimeout = 10 * time.Second

func runPromptsReload(args []string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts reload", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprintf(stderr, `usage: orch prompts reload [--kind k] [--session id] [--policy p]

Applies each live session's reload policy now, through the running daemon
(POST /api/v1/prompts/reload), instead of at its next check: notify rewrites
.orch/instructions.md with the current prompt and queues the reload turn,
restart closes the session at its next idle point and launches it again, pin
and next-launch leave it to the next launch. --policy overrides the kind's
policy for this call only; --policy restart restarts a session even when its
prompt has not changed. Ephemeral sessions (task, commit, planning, ...) keep
the prompt they launched with whatever --policy says.

With neither --kind nor --session it applies to every live persistent session
(%s). See docs/proposals/agent-extensibility.md X.3.

flags:
`, strings.Join(daemon.PersistentPromptKinds(), ", "))
		fset.PrintDefaults()
	}
	kind := fset.String("kind", "", "only the sessions of this agent kind (e.g. workingman, concierge, wolf)")
	sessionID := fset.String("session", "", "only this session: its id (ACP session id) or session key")
	policy := fset.String("policy", "", "the policy to apply instead of the kind's, for this call: "+strings.Join(api.ReloadPolicies, ", "))
	apiListen := fset.String("api-listen", "", "the daemon API's socket path or loopback host:port (default: ~/.workingman/api.sock if it exists, else the address in ~/.workingman/api.json, else 127.0.0.1:7078)")
	sessionsRoot := fset.String("sessions-root", "", "ACP sessions root, beside which the API token and socket live (default ~/.workingman/sessions)")
	asJSON := fset.Bool("json", false, "print the result as JSON")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "orch prompts reload: unexpected argument %q\n", pos[0])
		return 2
	}
	p, err := api.ParseReloadPolicy(*policy)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts reload: --policy: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	req := api.PromptReloadRequest{Kind: strings.TrimSpace(*kind), Session: strings.TrimSpace(*sessionID), Policy: p}
	res, addr, err := daemonPromptReload(ctx, *apiListen, *sessionsRoot, req)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts reload: %s\n", api.Message(err))
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return 1
		}
	} else {
		writePromptReload(stdout, res, addr)
	}
	for _, s := range res.Sessions {
		if s.Outcome == "error" {
			return 1
		}
	}
	return 0
}

// daemonPromptReload posts req to the daemon's API and returns its reply and
// the address it asked.
func daemonPromptReload(ctx context.Context, listen, sessionsRoot string, req api.PromptReloadRequest) (daemon.PromptReloadResult, string, error) {
	var res daemon.PromptReloadResult
	dir, err := workingmanDirFor(sessionsRoot)
	if err != nil {
		return res, "", err
	}
	tok, err := api.ReadToken(api.TokenPath(dir))
	if err != nil {
		return res, "", fmt.Errorf("no API token (is the daemon running?): %w", err)
	}
	addr := listen
	if addr == "" {
		addr = api.ResolveAddr(dir)
	}
	ctx, cancel := context.WithTimeout(ctx, promptsReloadTimeout)
	defer cancel()
	c := &api.Client{Addr: addr, Token: tok}
	w, err := c.ReloadPrompts(ctx, req)
	if err != nil {
		return res, addr, fmt.Errorf("the API at %s: %w", addr, err)
	}
	if err := json.Unmarshal(w.Body, &res); err != nil {
		return res, addr, fmt.Errorf("the API at %s: %w", addr, err)
	}
	return res, addr, nil
}

// writePromptReload prints res as a table.
func writePromptReload(w io.Writer, res daemon.PromptReloadResult, addr string) {
	fmt.Fprintf(w, "from: the daemon at %s\n", addr)
	if len(res.Sessions) == 0 {
		fmt.Fprintln(w, "no live session matched")
		return
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tKIND\tPOLICY\tFROM\tTO\tOUTCOME\tREASON")
	for _, s := range res.Sessions {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Session, s.Kind, s.Policy, orDash(s.From), orDash(s.To), s.Outcome, orDash(s.Reason))
	}
	_ = tw.Flush()
}
