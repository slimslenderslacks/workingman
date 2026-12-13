package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/tui"
)

// tuiOptions are `orch tui`'s flags.
type tuiOptions struct {
	roots        []string
	sessionsRoot string
	// api is the daemon API to attach to ("" for the file-based standalone
	// TUI): a unix socket path, or a loopback host:port.
	api       string
	token     string
	tokenFile string
}

// parseTUIFlags parses `orch tui`'s arguments. Errors (and -h) are written
// to stderr; the caller exits 2.
func parseTUIFlags(args []string, stderr io.Writer) (tuiOptions, error) {
	var o tuiOptions
	fs := flag.NewFlagSet("orch tui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: orch tui --root <dir> [--sessions-root dir]")
		fmt.Fprintln(stderr, "       orch tui --api <path/to/api.sock|host:port> [--api-token t | --api-token-file f]")
		fs.PrintDefaults()
	}
	var roots rootsFlag
	fs.Var(&roots, "root", "directory to scan for project.yaml files (repeatable); not with --api")
	// The TUI no longer shows an audit pane (tail -f the daemon's --audit-log
	// instead); the flag is still accepted so existing invocations don't break.
	_ = fs.String("audit-log", "", "deprecated and ignored: the TUI no longer shows the audit log; tail -f it instead")
	fs.StringVar(&o.sessionsRoot, "sessions-root", "", "sessions root the post-office store sits beside, for the inbox (default ~/.workingman/sessions; $WORKINGMAN_POST_OFFICE_DIR overrides the store)")
	fs.StringVar(&o.api, "api", "", "attach to a running daemon's API instead of reading the files: its unix socket (e.g. ~/.workingman/api.sock) or a loopback host:port. Reads, the event stream, ACP tabs (through the session relay) and every write go through the API")
	fs.StringVar(&o.token, "api-token", "", "the API's bearer token (default: --api-token-file, then $"+api.EnvToken+", then the token file beside the socket, ~/.workingman/api/token; see orch api token)")
	fs.StringVar(&o.tokenFile, "api-token-file", "", "file holding the API's bearer token")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("orch tui: unexpected argument %q", fs.Arg(0))
		fmt.Fprintln(stderr, err)
		return o, err
	}
	o.roots = roots
	o.api = strings.TrimSpace(o.api)
	if o.api == "" {
		if o.token != "" || o.tokenFile != "" {
			err := errors.New("orch tui: --api-token and --api-token-file need --api")
			fmt.Fprintln(stderr, err)
			return o, err
		}
		return o, nil
	}
	if len(o.roots) > 0 {
		err := errors.New("orch tui: --root and --api do not mix: with --api the daemon's roots are shown")
		fmt.Fprintln(stderr, err)
		return o, err
	}
	if err := checkTUIAPIAddr(o.api); err != nil {
		fmt.Fprintln(stderr, "orch tui:", err)
		return o, err
	}
	return o, nil
}

// checkTUIAPIAddr accepts a unix socket path (anything with a "/") or a
// loopback host:port: the bearer token is never sent off the machine.
func checkTUIAPIAddr(addr string) error {
	if strings.Contains(addr, "/") {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("--api %q: want a unix socket path or a loopback host:port", addr)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("--api %q: only a loopback address (127.0.0.1, [::1] or localhost) or a unix socket", addr)
}

// tuiAPIClient is the API client for o: o.api, with the token from
// --api-token, --api-token-file, $WORKINGMAN_API_TOKEN or the token file
// beside the socket — for a loopback address, the default workingman
// directory's.
func tuiAPIClient(o tuiOptions) (*api.Client, error) {
	tok, err := api.ResolveToken(o.token, o.tokenFile, o.api)
	if err != nil && !strings.Contains(o.api, "/") && o.tokenFile == "" {
		var dir string
		if dir, err = workingmanDirFor(o.sessionsRoot); err == nil {
			tok, err = api.ReadToken(api.TokenPath(dir))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("no API token for %s: %w (create one with `orch api token`, or pass --api-token / --api-token-file)", o.api, err)
	}
	return &api.Client{Addr: o.api, Token: tok}, nil
}

// tuiAttachTimeout bounds attaching to a daemon: reading its state, which
// fails fast when nothing listens.
const tuiAttachTimeout = 15 * time.Second

func runTUI(args []string) {
	o, err := parseTUIFlags(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if o.api != "" {
		c, err := tuiAPIClient(o)
		if err != nil {
			fmt.Fprintln(os.Stderr, "orch tui:", err)
			os.Exit(1)
		}
		actx, acancel := context.WithTimeout(ctx, tuiAttachTimeout)
		backend, err := tui.NewAPIBackend(actx, c)
		acancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "orch tui:", err)
			os.Exit(1)
		}
		if err := tui.Run(ctx, backend, nil); err != nil {
			log.Fatal(err)
		}
		return
	}

	// The inbox reads the post-office store directly, so it works here too,
	// with no daemon.
	postOfficeDir, err := postOfficeDirFor(o.sessionsRoot)
	if err != nil {
		log.Fatal(err)
	}
	// The standalone `orch tui` mode has no daemon to subscribe to, so the
	// sessions pane gets a nil source — the pane renders "(none)" in that
	// case. To see live sessions, run `orch --root=...` (the integrated
	// mode wires the daemon's WatchSessions into the TUI) or attach to a
	// running daemon with --api.
	// Standalone tui has no daemon/runner, so :session, :orch and :workspace are unavailable
	// (nil launcher).
	if err := tui.Run(ctx, tui.NewFileBackend(o.roots, nil, "", postOfficeDir, nil), nil); err != nil {
		log.Fatal(err)
	}
}
