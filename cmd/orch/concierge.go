package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/conciergetui"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// conciergeOptions are `orch concierge`'s flags.
type conciergeOptions struct {
	api, token, tokenFile, sessionsRoot string
	// placement is where the concierge's sandboxes open their terminals
	// (--placement); PlacementDefault is the terminal's own default.
	placement terminal.Placement
}

// conciergeAttachTimeout bounds finding the daemon and checking that it
// answers, before the chat takes the screen.
const conciergeAttachTimeout = 15 * time.Second

// runConcierge implements `orch concierge`: a chat with the sandbox-concierge
// agent over the running daemon's API (internal/conciergetui). It finds the
// daemon as `orch tui` does, summons the concierge, attaches to its session
// relay, and un-summons it on the way out; the sandboxes it launched stay.
func runConcierge(args []string, stderr io.Writer) int {
	return runConciergeWith(args, stderr, api.Discover, func(ctx context.Context, c *api.Client, p terminal.Placement) error {
		return conciergetui.Run(ctx, conciergetui.APIClient(c), conciergetui.Options{Stderr: stderr, Placement: p})
	})
}

// runConciergeWith is runConcierge with the daemon discovery and the chat
// as seams; the chat gets the --placement.
func runConciergeWith(args []string, stderr io.Writer, discover func(context.Context) ([]api.Daemon, error), chat func(context.Context, *api.Client, terminal.Placement) error) int {
	var o conciergeOptions
	fs := flag.NewFlagSet("orch concierge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.api, "api", "", "the daemon's API: its unix socket (e.g. ~/.workingman/api.sock) or a loopback host:port (default: the one running daemon)")
	fs.StringVar(&o.token, "api-token", "", "the API's bearer token (default: --api-token-file, then $"+api.EnvToken+", then the token file beside the socket)")
	fs.StringVar(&o.tokenFile, "api-token-file", "", "file holding the API's bearer token")
	fs.Func("placement", "where the terminals of the sandboxes the concierge launches open: panel (to the right of this pane) or tab (default: the terminal's own, a panel in Rex, a tab elsewhere); ctrl+t flips it in the chat", func(s string) error {
		p, err := terminal.ParsePlacement(s)
		o.placement = p
		return err
	})
	fs.StringVar(&o.sessionsRoot, "sessions-root", "", "sessions root whose workingman directory holds the token for a loopback --api (default ~/.workingman/sessions)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: orch concierge [--api <api.sock|host:port>] [--api-token t | --api-token-file f] [--placement panel|tab]")
		fmt.Fprintln(stderr, "  chat with the sandbox-concierge agent, which builds interactive sandboxes; the daemon must be running with --acp-image.")
		fmt.Fprintln(stderr, "  enter sends, esc or ctrl+c cancels a running turn, ctrl+t flips new terminals between tab and panel,")
		fmt.Fprintln(stderr, "  ctrl+c at an idle prompt or ctrl+d quits. Quitting un-summons")
		fmt.Fprintln(stderr, "  the concierge; the sandboxes it launched stay until you remove them.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	o.api = strings.TrimSpace(o.api)
	if o.api == "" && (o.token != "" || o.tokenFile != "") {
		fmt.Fprintln(stderr, "orch concierge: --api-token and --api-token-file need --api")
		return 2
	}
	if o.api != "" {
		if err := checkTUIAPIAddr(o.api); err != nil {
			fmt.Fprintln(stderr, "orch concierge:", err)
			return 2
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	c, err := conciergeClient(ctx, o, discover)
	if err != nil {
		fmt.Fprintln(stderr, "orch concierge:", err)
		return 1
	}
	if err := chat(ctx, c, o.placement); err != nil {
		fmt.Fprintln(stderr, "orch concierge:", err)
		return 1
	}
	return 0
}

// conciergeClient is the API client of the daemon to chat through: --api,
// or the one running daemon discovered. It checks that the daemon answers.
func conciergeClient(ctx context.Context, o conciergeOptions, discover func(context.Context) ([]api.Daemon, error)) (*api.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, conciergeAttachTimeout)
	defer cancel()
	if o.api == "" {
		daemons, err := discover(ctx)
		if err != nil {
			return nil, fmt.Errorf("looking for a running daemon: %w", err)
		}
		switch len(daemons) {
		case 0:
			return nil, errors.New("no running daemon found: start one (orch daemon --acp-image ..., or brew services start workingman), or pass --api")
		case 1:
			o.api, o.tokenFile = daemons[0].Addr, daemons[0].TokenPath
		default:
			var b strings.Builder
			fmt.Fprintf(&b, "%d daemons are running; pick one with --api <address>:", len(daemons))
			for _, d := range daemons {
				b.WriteString("\n  " + describeDaemon(d))
			}
			return nil, errors.New(b.String())
		}
	}
	c, err := tuiAPIClient(tuiOptions{api: o.api, token: o.token, tokenFile: o.tokenFile, sessionsRoot: o.sessionsRoot})
	if err != nil {
		return nil, err
	}
	if err := c.Get(ctx, api.Prefix+"/status", &struct{}{}); err != nil {
		return nil, fmt.Errorf("the daemon at %s does not answer: %s", o.api, api.Message(err))
	}
	return c, nil
}

// conciergeEnabled decides whether the daemon runs the concierge launch
// surface, and says why (for the audit log). Like the workingman agent it needs
// the ACP launcher: the agent is a persistent sandboxed session with
// read-only mounts, which the terminal-tab path cannot provide.
func conciergeEnabled(mode workingmanFlag, acp bool) (bool, string) {
	switch mode {
	case workingmanOff:
		return false, "--concierge=off"
	case workingmanOn:
		if !acp {
			return false, "--concierge needs --acp-image"
		}
		return true, "--concierge"
	}
	if !acp {
		return false, "auto: no --acp-image"
	}
	return true, "auto: ACP agents on"
}

// absPathIfSet is absPath, except that an empty path stays empty (the daemon's
// default applies).
func absPathIfSet(p string) string {
	if p == "" {
		return ""
	}
	return absPath(p)
}
