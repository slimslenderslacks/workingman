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
	"sync"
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
	// noAPI (--no-api or --api=off) forces the file-based TUI even when a
	// daemon is running.
	noAPI bool
}

// parseTUIFlags parses `orch tui`'s arguments. Errors (and -h) are written
// to stderr; the caller exits 2.
func parseTUIFlags(args []string, stderr io.Writer) (tuiOptions, error) {
	var o tuiOptions
	fs := flag.NewFlagSet("orch tui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: orch tui                    attach to the running daemon, if exactly one is found (else the file-based TUI)")
		fmt.Fprintln(stderr, "       orch tui --root <dir> [--sessions-root dir]  the file-based TUI over <dir>, without looking for a daemon")
		fmt.Fprintln(stderr, "       orch tui --api <path/to/api.sock|host:port> [--api-token t | --api-token-file f]")
		fmt.Fprintln(stderr, "       orch tui --no-api [--root <dir>]  the file-based TUI even when a daemon is running")
		fmt.Fprintln(stderr, "With no --api, --root or --no-api, orch tui looks for running daemons ($"+api.EnvDaemonsDir+" overrides the registry, ~/.workingman/daemons):")
		fmt.Fprintln(stderr, "one is attached to as if --api named it; with none it reads the files; with several it lists them and asks for --api.")
		fs.PrintDefaults()
	}
	var roots rootsFlag
	fs.Var(&roots, "root", "directory to scan for project.yaml files (repeatable); not with --api")
	// The TUI no longer shows an audit pane (tail -f the daemon's --audit-log
	// instead); the flag is still accepted so existing invocations don't break.
	_ = fs.String("audit-log", "", "deprecated and ignored: the TUI no longer shows the audit log; tail -f it instead")
	fs.StringVar(&o.sessionsRoot, "sessions-root", "", "sessions root the post-office store sits beside, for the inbox (default ~/.workingman/sessions; $WORKINGMAN_POST_OFFICE_DIR overrides the store)")
	fs.StringVar(&o.api, "api", "", "attach to a running daemon's API instead of reading the files: its unix socket (e.g. ~/.workingman/api.sock) or a loopback host:port. Reads, the event stream, ACP tabs (through the session relay) and every write go through the API. Default: the one running daemon, if exactly one is found; \"off\" is --no-api")
	fs.BoolVar(&o.noAPI, "no-api", false, "do not look for a running daemon: read the files (the standalone TUI)")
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
	if o.api == "off" {
		o.api, o.noAPI = "", true
	} else if o.noAPI && o.api != "" {
		err := errors.New("orch tui: --api and --no-api do not mix")
		fmt.Fprintln(stderr, err)
		return o, err
	}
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

// tuiMode is how `orch tui` runs: attached to the API at api ("" for the
// file-based TUI), with the token file tokenFile ("" to resolve it as for
// an explicit --api).
type tuiMode struct {
	api       string
	tokenFile string
	// daemon is the discovered daemon attached to; nil for an explicit
	// --api or the file-based TUI.
	daemon *api.Daemon
}

// wantsDiscovery reports whether o leaves the mode to discovery: no --api,
// no --no-api, and no --root (roots ask for the file-based TUI over them).
func wantsDiscovery(o tuiOptions) bool {
	return o.api == "" && !o.noAPI && len(o.roots) == 0
}

// chooseTUIMode picks the mode for o given the live daemons discovered
// (only consulted when [wantsDiscovery]): an explicit --api wins; --no-api
// or --root is the file-based TUI; then one daemon is attached to, none is
// the file-based TUI, and several are an error listing them.
func chooseTUIMode(o tuiOptions, daemons []api.Daemon) (tuiMode, error) {
	if o.api != "" {
		return tuiMode{api: o.api, tokenFile: o.tokenFile}, nil
	}
	if !wantsDiscovery(o) {
		return tuiMode{}, nil
	}
	switch len(daemons) {
	case 0:
		return tuiMode{}, nil
	case 1:
		d := daemons[0]
		return tuiMode{api: d.Addr, tokenFile: d.TokenPath, daemon: &d}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d daemons are running; pick one with --api <address> (or --no-api for the file-based TUI):", len(daemons))
	for _, d := range daemons {
		b.WriteString("\n  " + describeDaemon(d))
	}
	return tuiMode{}, errors.New(b.String())
}

// describeDaemon is d on one line: pid, address, roots and start time.
func describeDaemon(d api.Daemon) string {
	pid := "?"
	if d.PID > 0 {
		pid = fmt.Sprint(d.PID)
	}
	roots := "(none)"
	if len(d.Roots) > 0 {
		roots = strings.Join(d.Roots, ",")
	}
	started := "?"
	if !d.StartedAt.IsZero() {
		started = d.StartedAt.Local().Format(time.RFC3339)
	}
	return fmt.Sprintf("pid %s  --api %s  roots %s  started %s", pid, d.Addr, roots, started)
}

// resolveTUIMode discovers the running daemons when o leaves it to
// discovery, and picks the mode ([chooseTUIMode]). A registry that cannot
// be read is reported on stderr and treated as no daemon.
func resolveTUIMode(ctx context.Context, o tuiOptions, discover func(context.Context) ([]api.Daemon, error), stderr io.Writer) (tuiMode, error) {
	var daemons []api.Daemon
	if wantsDiscovery(o) {
		var err error
		if daemons, err = discover(ctx); err != nil {
			fmt.Fprintf(stderr, "orch tui: looking for a running daemon: %v; using the files\n", err)
			daemons = nil
		}
	}
	return chooseTUIMode(o, daemons)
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

// tuiWarnings collects the API backend's warnings while the TUI holds the
// screen, to print once it exits: each distinct one once, up to
// maxTUIWarnings.
type tuiWarnings struct {
	mu   sync.Mutex
	seen map[string]bool
	list []string
}

const maxTUIWarnings = 10

func (w *tuiWarnings) add(msg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[msg] || len(w.list) >= maxTUIWarnings {
		return
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.seen[msg] = true
	w.list = append(w.list, msg)
}

func (w *tuiWarnings) print(out io.Writer) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, m := range w.list {
		fmt.Fprintln(out, "orch tui: warning:", m)
	}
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

	mode, err := resolveTUIMode(ctx, o, api.Discover, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "orch tui:", err)
		os.Exit(1)
	}
	if mode.daemon != nil {
		fmt.Fprintln(os.Stderr, "orch tui: attaching to the running daemon:", describeDaemon(*mode.daemon))
	}
	if mode.api != "" {
		o.api, o.tokenFile = mode.api, mode.tokenFile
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
		warns := &tuiWarnings{}
		backend.Warn = warns.add
		err = tui.Run(ctx, backend, nil)
		warns.print(os.Stderr)
		if err != nil {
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
	// case. To see live sessions, run `orch daemon --root=...` and attach
	// to it with --api.
	// Standalone tui has no daemon/runner, so :session, :orch and :workspace are unavailable
	// (nil launcher).
	if err := tui.Run(ctx, tui.NewFileBackend(o.roots, "", postOfficeDir), nil); err != nil {
		log.Fatal(err)
	}
}
