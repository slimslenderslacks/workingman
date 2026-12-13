package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/daemon"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/power"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/scheduler"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/terminal"
	"github.com/slimslenderslacks/work/internal/tui"
	"github.com/slimslenderslacks/work/internal/workspace"
)

type rootsFlag []string

func (r *rootsFlag) String() string { return strings.Join(*r, ",") }
func (r *rootsFlag) Set(s string) error {
	abs, err := filepath.Abs(s)
	if err != nil {
		return err
	}
	*r = append(*r, abs)
	return nil
}

// usageHeader is the top of `orch --help`: the daemon is the default command,
// the subcommands are dispatched by main before flag parsing, so the flag
// package's own listing (which follows) would not mention them.
const usageHeader = `usage: orch --root <dir> [flags]        run the daemon, with the TUI unless --headless
       orch daemon --root <dir> [flags] run only the daemon, API on its socket (--api=unix), e.g. in the background with &; see orch daemon -h
       orch tui --root <dir>            run only the TUI over a directory
       orch status [--json]             print the running daemon's state snapshot
       orch status --api [--follow]     the same through the daemon's API, then (--follow) its live event stream
       orch setup [--ca-name n|--ca-file f|--no-ca]   prepare ~/.workingman: extra-ca.pem from the keychain, API and post-office tokens
       orch api token [--rotate]        create or rotate the API's bearer token (see --api)
       orch gui [--project id]          open the web GUI, logged in (needs --api=loopback)
       orch catchup <project-path>      fire a behind project's schedule once, now (used by sleepy-head)
       orch session prompt <id> [text]  send a prompt into a live agent session (e.g. resume one stalled after an API error)
       orch concierge                   summon the sandbox-concierge agent (an ACP tab that builds interactive sandboxes)
       orch whatsapp <subcommand>       set up and check the WhatsApp channel (see docs/how-to/channels.md)
       orch signal <subcommand>         set up and check the Signal channel (see docs/how-to/channels.md)
       orch slack <subcommand>          set up and check the Slack channel (see docs/how-to/channels.md)
       orch service install|uninstall|status   run the daemon in the background via launchd (macOS)
       orch version                     print the version, commit and build date (also --version)

whatsapp subcommands:
  setup    configure the Business Cloud API channel: credentials, owner allowlist, webhook
  status   show the (masked) config, Graph reachability and the webhook listener
  test     send a test message and print its id or the error
  pair     link a personal WhatsApp number to the bridge backend by QR code

signal subcommands:
  setup    configure signal-cli URL, account, owner allowlist, optional groups and routes
  status   show the (masked) config and whether signal-cli is reachable and registered
  test     send a test message and print its timestamp or the error

slack subcommands:
  setup    configure the gateway URL, conversation (default: your DM-to-self), allow_from and the post-office route
  status   show the config, whether the gateway serves the slack tools, and the watch list and cursors
  test     post a test message and wait for a reply in its thread

Run "orch <subcommand> -h" for a subcommand's flags. Daemon flags:

`

func main() {
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version" || args[0] == "-version") {
		fmt.Fprintln(os.Stdout, versionLine("orch"))
		return
	}
	if len(args) > 0 && args[0] == "tui" {
		runTUI(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "daemon" {
		runDaemonCommand(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "status" {
		os.Exit(runStatus(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "setup" {
		os.Exit(runSetup(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "api" {
		os.Exit(runAPI(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "gui" {
		os.Exit(runGUI(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "catchup" {
		os.Exit(runCatchup(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "session" {
		os.Exit(runSession(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "concierge" {
		os.Exit(runConcierge(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "help" {
		fmt.Fprint(os.Stdout, usageHeader)
		return
	}
	if len(args) > 0 && args[0] == "whatsapp" {
		os.Exit(runWhatsApp(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "service" {
		os.Exit(runService(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "signal" {
		os.Exit(runSignal(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "slack" {
		os.Exit(runSlack(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	runDaemon(args)
}

// runDaemon is the default entry point. It builds the daemon and, unless
// --headless is set, runs a TUI in the same process that subscribes to the
// daemon's live session and project state. Headless mode is the CI path and
// keeps the pre-TUI behaviour: pure daemon loop, no terminal UI.
func runDaemon(args []string) {
	serveDaemon(mustParseDaemonFlags(args, false))
}

// serveDaemon runs the daemon the flags describe: with the embedded TUI, or
// without it for --headless and `orch daemon` (o.background, which also
// detaches from the terminal; see prepareBackground).
func serveDaemon(o *daemonFlags) {
	apiCfg, err := apiConfigFor(o.apiMode, o.apiListen, o.sessionsRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orch: %v\n", err)
		os.Exit(2)
	}
	if o.background {
		if err := checkBackgroundAPI(apiCfg, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "orch daemon: %v\n", err)
			os.Exit(1)
		}
		prepareBackground()
	}

	if err := os.MkdirAll(filepath.Dir(o.auditPath), 0o755); err != nil {
		log.Fatalf("mkdir audit log dir: %v", err)
	}
	f, err := os.OpenFile(o.auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatalf("open audit log: %v", err)
	}
	defer f.Close()
	a := audit.New(f)
	// Pre-load the in-memory audit tail from what earlier runs wrote so the
	// state snapshot's recent-events list is useful immediately after a restart.
	if lines, err := audit.TailFile(o.auditPath, 500); err == nil {
		a.Seed(lines)
	}

	// Commit signing relies on the private ssh-agent that start.sh starts
	// and exports as SSH_AUTH_SOCK. We never redirect it: if it is unset or is
	// the macOS launchd agent (no signing key), warn loudly instead.
	if sshAgentUnusable(os.Getenv("SSH_AUTH_SOCK")) {
		a.Log("ssh_auth_sock_unusable",
			"path", os.Getenv("SSH_AUTH_SOCK"),
			"detail", "SSH_AUTH_SOCK is unset or the macOS launchd agent; commit signing will fail — start orch via workingman-start-okta/-personal so it runs with the private ssh-agent")
	} else {
		// Host-side git (wsp clones/fetches, applyBaseBranches' `git fetch`)
		// must use the private agent too, never 1Password's: see
		// pinHostGitToPrivateAgent.
		for _, kv := range pinHostGitToPrivateAgent(os.Getenv, os.Setenv) {
			a.Log("host_git_env", "set", kv)
		}
	}

	// Resolve an optional local --acp-kit to an absolute path up front: every
	// acp-wrapper (and session.json) gets this value, and a relative one would
	// otherwise depend on the cwd orch happened to start in. A stale or
	// mismatched kit rewrites the image's claude-acp-client, leaving a sandbox
	// with the stock mcp-gateway MCP server instead of okta-gateway, so say so
	// loudly.
	resolvedKit, kitWarnings := resolveAcpKit(o.acpKit, o.acpImage)
	o.acpKit = resolvedKit
	acp := acpEnabled(o.acpKit, o.acpImage)
	for _, w := range kitWarnings {
		fmt.Fprintln(os.Stderr, "orch: warning:", w)
		a.Log("acp_kit_warning", "kit", o.acpKit, "image", o.acpImage, "detail", w)
	}

	// The per-laptop extra CA bundle: an invalid one fails startup here rather
	// than every sandbox launch later. Expired certs only warn, because the
	// file may still hold a valid root beside them.
	extraCA, err := loadExtraCACerts(o.extraCACerts, os.Stderr, a)
	if err != nil {
		log.Fatalf("orch: --extra-ca-certs: %v", err)
	}

	wsMgr, err := buildWorkspaceManager(o.workspaceMode, o.stubRoot)
	if err != nil {
		log.Fatal(err)
	}

	// A GUI-launched daemon inherits the bare macOS default PATH, missing
	// the Nix profiles, Homebrew, etc. Augment so child processes (claude in
	// its terminal tab, git, wsp, ...) can find their binaries; the tab
	// launcher forwards this PATH into the tabs it opens.
	agent.AugmentSearchPath(agent.DefaultPATHCandidates())

	// Sessions that need a human at a real TTY — the --wolf-host wolf, the
	// TUI's :session/:orch/:workspace — open in a new tab of the user's terminal. The
	// terminal is resolved when a tab is first needed (detected from the
	// environment, else ~/.config/workingman/settings.yaml), so an unknown
	// terminal only fails the launch that needs one.
	tabs := &terminal.TabLauncher{}

	r := &runner.Runner{
		Workspaces: wsMgr,
		Launcher:   tabs,
		Audit:      a,
		// Command defaults to claude-code via runner.DefaultCommandBuilder.
		SessionsRoot:      o.sessionsRoot,
		MCPGatewayURL:     strings.TrimSpace(o.mcpGatewayURL),
		MCPGatewayServers: splitList(o.mcpGatewayServers),
		MCPGatewayStatic:  o.mcpGatewayStatic,
		ExtraCACerts:      extraCA,

		WorkingmanAgentMCPStatic: !o.workingmanMCPDynamic,
	}
	a.Log("mcp_gateway_config", "url", r.MCPGatewayURL, "default_servers", strings.Join(r.MCPGatewayServers, ","), "static", strconv.FormatBool(r.MCPGatewayStatic),
		"workingman_agent_dynamic", strconv.FormatBool(r.MCPGatewayDynamic(agent.WorkingmanAgent)))

	// In ACP mode (--acp-image or --acp-kit), non-interactive agents (planning/task/commit/
	// archive) are launched as acp-wrapper-backed ACP sessions rather than
	// terminal tabs running `sbx exec claude -p`. The wrapper is a host process: its
	// stderr (diagnostics) goes to a log file so it never corrupts the TUI
	// alt-screen. The wolf also runs as a (persistent) ACP session unless
	// --wolf-host is set, in which case it keeps the tab launcher above.
	if acp {
		acpLogPath := filepath.Join(filepath.Dir(o.auditPath), "acp-wrapper.log")
		acpLog, err := os.OpenFile(acpLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			log.Fatalf("open acp-wrapper log: %v", err)
		}
		defer acpLog.Close()
		r.AcpLauncher = &agent.ProcessLauncher{Stderr: acpLog}
		r.Kit = o.acpKit
		r.Image = o.acpImage
		r.Prewarm = o.prewarm
		r.AcpWrapperPath = o.acpWrapper
		r.SessionsRoot = o.sessionsRoot
		r.WolfOnHost = o.wolfHost
		r.PersistentUnblockGrace = o.wolfUnblockGrace
		r.PersistentIdleTimeout = o.wolfIdleTimeout
	} else {
		// No ACP image or kit configured: keep the legacy sandboxed terminal-tab path for
		// non-interactive agents so the daemon still functions standalone.
		r.Sandbox = runner.DefaultSandboxCreator
	}

	stateDir, err := stateDirFor(o.sessionsRoot)
	if err != nil {
		log.Fatal(err)
	}
	postOfficeDir, err := postOfficeDirFor(o.sessionsRoot)
	if err != nil {
		log.Fatal(err)
	}
	ch, err := setupChannels(o.channelsConfig, filepath.Dir(o.auditPath), stateDir, postOfficeDir, a)
	if err != nil {
		log.Fatalf("channels: %v", err)
	}
	defer ch.stop(a)

	dopts := []daemon.Option{
		daemon.WithRunner(r),
		daemon.WithScheduler(scheduler.New()),
		daemon.WithCronState(filepath.Join(stateDir, "cron_state.json")),
		daemon.WithMaxParallelTasks(o.maxParallelTasks),
	}
	if apiCfg.Enabled() {
		dopts = append(dopts, daemon.WithAPI(apiCfg))
	}
	if !o.headless {
		// The integrated TUI is fed by the event publisher, API or not.
		dopts = append(dopts, daemon.WithEventBus())
	}
	if o.requireAC {
		dopts = append(dopts, daemon.WithPowerSource(power.New(), 0))
	}
	if r.MCPGatewayURL != "" {
		// The daemon's own github-only gateway, for the PR fingerprint check.
		// Its record lives beside the per-sandbox ones, in a subdirectory the
		// wrappers' sweep never looks at.
		gwRoot, err := r.ResolveSessionsRoot()
		if err != nil {
			log.Fatal(err)
		}
		dopts = append(dopts, daemon.WithReviewGateway(daemon.ReviewGatewayConfig{
			BaseURL:  r.MCPGatewayURL,
			StateDir: daemon.ReviewGatewayStateDir(mcpgateway.StateDir(gwRoot)),
		}))
	}
	dopts = append(dopts, ch.options(a)...)
	stateFilePath, err := resolveStateFile(o.stateFile, o.sessionsRoot)
	if err != nil {
		log.Fatal(err)
	}
	if stateFilePath != "" {
		dopts = append(dopts,
			daemon.WithStateFile(stateFilePath, 0),
			daemon.WithRuntimeInfo(daemon.RuntimeInfo{
				WorkspaceManager: o.workspaceMode,
				AcpKit:           o.acpKit,
				AcpImage:         o.acpImage,
				AcpWrapper:       o.acpWrapper,
				ExtraCACerts:     extraCA,
				SessionsRoot:     o.sessionsRoot,
				AuditLog:         absPath(o.auditPath),
				Headless:         o.headless,
			}),
		)
	}
	if on, why := workingmanAgentEnabled(o.workingmanMode, acp); on {
		dopts = append(dopts, daemon.WithWorkingmanAgent(daemon.WorkingmanAgentConfig{
			AuditLog: absPath(o.auditPath),
		}))
		a.Log("workingman_agent_flag", "enabled", "true", "why", why)
	} else {
		if o.workingmanMode == workingmanOn {
			log.Fatalf("%s", why) // asked for explicitly: don't silently run without it
		}
		a.Log("workingman_agent_flag", "enabled", "false", "why", why)
	}
	if on, why := stepUpAgentEnabled(o.stepUpMode, acp, postOfficeReachable); on {
		dopts = append(dopts, daemon.WithStepUpAgent(daemon.StepUpAgentConfig{
			AuditLog: absPath(o.auditPath),
		}))
		a.Log("step_up_agent_flag", "enabled", "true", "why", why)
	} else {
		if o.stepUpMode == workingmanOn {
			log.Fatalf("%s", why)
		}
		a.Log("step_up_agent_flag", "enabled", "false", "why", why)
	}
	if on, why := conciergeEnabled(o.conciergeMode, acp); on {
		dopts = append(dopts, daemon.WithConcierge(daemon.ConciergeConfig{
			Dir:        absPathIfSet(o.conciergeDir),
			DirRoots:   o.conciergeRoots,
			MaxPerHour: o.conciergeMaxPerHour,
		}))
		a.Log("concierge_flag", "enabled", "true", "why", why)
	} else {
		if o.conciergeMode == workingmanOn {
			log.Fatalf("%s", why)
		}
		a.Log("concierge_flag", "enabled", "false", "why", why)
	}
	d, err := daemon.New(o.roots, a, dopts...)
	if err != nil {
		log.Fatal(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	ch.start(ctx, a, d)

	a.Log("daemon_start",
		"pid", fmt.Sprintf("%d", os.Getpid()),
		"workspace_manager", o.workspaceMode,
		"roots", strings.Join(o.roots, ","),
		"headless", fmt.Sprintf("%t", o.headless),
		"terminal", terminal.Detect(os.Getenv),
		"acp_kit", o.acpKit,
		"acp_image", o.acpImage,
		"wolf_host", fmt.Sprintf("%t", o.wolfHost),
		"require_ac", fmt.Sprintf("%t", o.requireAC),
		"state_file", stateFilePath,
		"api", string(apiCfg.Mode),
	)

	if o.headless {
		restoreLog := func() {}
		if o.background {
			// Nobody may be watching stderr once the terminal is gone: send
			// log output to daemon.log, as the TUI mode does, after saying
			// where to find the daemon.
			logPath, logFile := openDaemonLog(o.auditPath)
			defer logFile.Close()
			restoreLog = redirectStdlibLog(logFile)
			defer restoreLog()
			r.LifecycleLog = logPath
			fmt.Fprintln(os.Stderr, daemonStartLine(os.Getpid(), apiCfg, logPath))
		}
		if err := d.Run(ctx); err != nil {
			ch.stop(a)
			a.Log("daemon_error", "err", err.Error())
			restoreLog()
			log.Fatal(err)
		}
		ch.stop(a)
		a.Log("daemon_stop")
		return
	}

	// Stdlib log writes to stderr by default; with the TUI on the alt-screen
	// any stray log line would tear the rendering. Redirect to a sibling of
	// the audit log so the output is preserved without corrupting the UI.
	// Anything fatal that happens *before* this point still goes to stderr,
	// which is what we want — the TUI isn't up yet.
	logPath, logFile := openDaemonLog(o.auditPath)
	defer logFile.Close()
	restoreLog := redirectStdlibLog(logFile)
	defer restoreLog()
	// acp-wrappers append their `sandbox lifecycle:` lines here too, so a
	// task sandbox's bring-up reads as one trace (internal/lifecycle).
	r.LifecycleLog = logPath

	daemonErrCh := make(chan error, 1)
	go func() {
		daemonErrCh <- d.Run(ctx)
	}()

	sessCh := adaptSessionFeed(ctx, d.WatchSessions(ctx, 0))

	// The TUI watches the same ACP sessions root the runner writes to, so the
	// `a`-key tab view shows one tab per live ACP session. Only meaningful when
	// non-interactive agents run as ACP sessions (ACP mode); otherwise no
	// ACP sessions exist, so we skip the watcher.
	acpSessionsRoot := ""
	if acp {
		acpSessionsRoot = o.sessionsRoot
		if acpSessionsRoot == "" {
			if def, err := session.DefaultRoot(); err == nil {
				acpSessionsRoot = def
			}
		}
	}

	// The TUI follows the daemon's event bus, the stream behind the API's
	// /events, rather than polling the project roots, the sessions root and
	// the post-office store.
	tuiErr := tui.Run(ctx, tui.NewHubBackend(d.Events(), sessCh, acpSessionsRoot, postOfficeDir, interactiveLauncher{d}), tabs)

	// TUI exited — either the user quit or ctx was already cancelled. Cancel
	// to be sure, then wait for the daemon to wind down so its shutdown
	// (watcher close, scheduler stop, sessions closed) completes before we
	// return.
	cancel()
	daemonErr := <-daemonErrCh
	ch.stop(a)

	a.Log("daemon_stop")

	// Restore stderr logging before surfacing errors so the user actually
	// sees them. defer would also do this, but we want the message on the
	// real stderr instead of buried in daemon.log.
	restoreLog()
	if daemonErr != nil {
		a.Log("daemon_error", "err", daemonErr.Error())
		fmt.Fprintf(os.Stderr, "daemon: %v\n", daemonErr)
		os.Exit(1)
	}
	if tuiErr != nil {
		fmt.Fprintf(os.Stderr, "tui: %v\n", tuiErr)
		os.Exit(1)
	}
}

// adaptSessionFeed bridges daemon.SessionInfo snapshots into the tui's
// SessionView shape so the two packages stay decoupled. The output channel
// closes when in closes or ctx is done.
func adaptSessionFeed(ctx context.Context, in <-chan []daemon.SessionInfo) <-chan []tui.SessionView {
	out := make(chan []tui.SessionView)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case infos, ok := <-in:
				if !ok {
					return
				}
				views := make([]tui.SessionView, len(infos))
				for i, s := range infos {
					views[i] = tui.SessionView{
						ID:          s.ID,
						AgentName:   s.AgentName,
						Project:     s.Project,
						TabName:     s.TabName,
						Status:      string(s.Status),
						StartedAt:   s.StartedAt,
						TaskName:    s.TaskName,
						Interactive: s.Interactive,
						SandboxName: s.SandboxName,
						Harness:     s.Harness,
						Model:       s.Model,
						Mounts:      s.Mounts,
						MCPs:        s.MCPs,
						MCPDynamic:  s.MCPDynamic,
						Terminal:    s.Terminal,
					}
				}
				select {
				case out <- views:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// openDaemonLog opens daemon.log, the sibling of the audit log that stdlib
// log output goes to whenever stderr is not the place for it. It exits on
// failure.
func openDaemonLog(auditPath string) (string, *os.File) {
	logPath := filepath.Join(filepath.Dir(auditPath), "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatalf("open daemon log: %v", err)
	}
	return logPath, logFile
}

// redirectStdlibLog points the default logger at w and returns a function that
// restores the prior state. Idempotent: calling the returned function a second
// time is a no-op.
func redirectStdlibLog(w io.Writer) func() {
	prevOut := log.Writer()
	prevFlags := log.Flags()
	prevPrefix := log.Prefix()
	log.SetOutput(w)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetPrefix("orch ")
	var restored bool
	return func() {
		if restored {
			return
		}
		restored = true
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		log.SetPrefix(prevPrefix)
	}
}

func runTUI(args []string) {
	fs := flag.NewFlagSet("orch tui", flag.ExitOnError)
	var roots rootsFlag
	fs.Var(&roots, "root", "directory to scan for project.yaml files (repeatable)")
	// The TUI no longer shows an audit pane (tail -f the daemon's --audit-log
	// instead); the flag is still accepted so existing invocations don't break.
	_ = fs.String("audit-log", "", "deprecated and ignored: the TUI no longer shows the audit log; tail -f it instead")
	sessionsRoot := fs.String("sessions-root", "", "sessions root the post-office store sits beside, for the inbox (default ~/.workingman/sessions; $WORKINGMAN_POST_OFFICE_DIR overrides the store)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	// The inbox reads the post-office store directly, so it works here too,
	// with no daemon.
	postOfficeDir, err := postOfficeDirFor(*sessionsRoot)
	if err != nil {
		log.Fatal(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// The standalone `orch tui` mode has no daemon to subscribe to, so the
	// sessions pane gets a nil source — the pane renders "(none)" in that
	// case. To see live sessions, run `orch --root=...` (the integrated
	// mode wires the daemon's WatchSessions into the TUI).
	// Standalone tui has no daemon/runner, so :session, :orch and :workspace are unavailable
	// (nil launcher). Run `orch --root=...` for the integrated experience.
	if err := tui.Run(ctx, tui.NewFileBackend(roots, nil, "", postOfficeDir, nil), nil); err != nil {
		log.Fatal(err)
	}
}

// interactiveLauncher adapts the daemon's interactive-session methods to the
// tui.InteractiveLauncher interface, keeping the tui package decoupled from the
// daemon the same way adaptSessionFeed does for the sessions feed.
type interactiveLauncher struct{ d *daemon.Daemon }

func (l interactiveLauncher) OpenSession(ctx context.Context, projectPath string) (string, error) {
	return l.d.OpenInteractiveSession(ctx, projectPath)
}

func (l interactiveLauncher) OpenOrchDir(ctx context.Context, projectPath string) (string, error) {
	return l.d.OpenOrchDirTab(ctx, projectPath)
}

func (l interactiveLauncher) OpenWorkspaceDir(ctx context.Context, projectPath string) (string, error) {
	return l.d.OpenWorkspaceDirTab(ctx, projectPath)
}

func (l interactiveLauncher) WorkspaceDir(_ context.Context, projectPath string) (string, error) {
	return l.d.WorkspaceDir(projectPath)
}

func (l interactiveLauncher) OpenTaskWorktreeDir(ctx context.Context, projectPath, taskPath string) (string, error) {
	return l.d.OpenTaskWorktreeDirTab(ctx, projectPath, taskPath)
}

func (l interactiveLauncher) OpenTaskSession(ctx context.Context, projectPath, taskPath string) (string, error) {
	return l.d.OpenTaskSession(ctx, projectPath, taskPath)
}

// SandboxAlive lets the TUI's ACP watcher share the daemon's cached `sbx ls`
// (tui.SandboxProber).
func (l interactiveLauncher) SandboxAlive(ctx context.Context, name string) (bool, error) {
	return l.d.SandboxAlive(ctx, name)
}

func (l interactiveLauncher) RestartSession(ctx context.Context, name string) (string, error) {
	return l.d.RestartInteractiveSession(ctx, name)
}

func (l interactiveLauncher) UnsummonAgent(ctx context.Context, who string) error {
	_, err := l.d.UnsummonAgent(ctx, who)
	return err
}

func (l interactiveLauncher) DeleteSession(ctx context.Context, name string) error {
	return l.d.DeleteInteractiveSession(ctx, name)
}

// sshAgentUnusable reports whether current is an SSH_AUTH_SOCK that cannot
// hold the signing key: unset, or the macOS system (launchd) agent a GUI/login
// shell inherits. Any other value is assumed to be the private agent.
func sshAgentUnusable(current string) bool {
	return current == "" || strings.Contains(current, "com.apple.launchd")
}

// pinHostGitToPrivateAgent makes every host-side git/ssh the daemon spawns
// (wsp, git, and their children inherit orch's environment) use the private
// ssh-agent start.sh loaded once from 1Password, so nothing after startup ever
// reaches 1Password and prompts for a fingerprint:
//
//   - GIT_SSH_COMMAND gets `-o IdentityAgent=SSH_AUTH_SOCK`. A typical
//     1Password setup puts `IdentityAgent ~/Library/Group Containers/...1password.../agent.sock`
//     in ~/.ssh/config, which overrides SSH_AUTH_SOCK, so every ssh fetch/clone
//     would otherwise go through 1Password's agent. Command-line -o options win
//     over ssh_config. An existing GIT_SSH_COMMAND is extended, not replaced.
//   - gpg.ssh.program is forced to ssh-keygen (appended via GIT_CONFIG_COUNT/
//     KEY_n/VALUE_n) so a host-side signed commit or tag never runs 1Password's
//     op-ssh-sign; ssh-keygen signs through SSH_AUTH_SOCK, i.e. the private agent.
//     Only gpg.ssh.program is set — not user.signingkey/gpg.format/commit.gpgsign,
//     which gitsign.Resolve reads to decide whether sandboxes sign.
//
// Callers only invoke it when SSH_AUTH_SOCK is the private agent. It returns
// the KEY=VALUE pairs it set, for the audit log.
func pinHostGitToPrivateAgent(getenv func(string) string, setenv func(string, string) error) []string {
	var set []string
	put := func(k, v string) {
		if setenv(k, v) == nil {
			set = append(set, k+"="+v)
		}
	}
	const agentOpt = "-o IdentityAgent=SSH_AUTH_SOCK"
	switch cur := strings.TrimSpace(getenv("GIT_SSH_COMMAND")); {
	case cur == "":
		put("GIT_SSH_COMMAND", "ssh "+agentOpt)
	case !strings.Contains(cur, "IdentityAgent"):
		put("GIT_SSH_COMMAND", cur+" "+agentOpt)
	}
	n := 0
	if c := strings.TrimSpace(getenv("GIT_CONFIG_COUNT")); c != "" {
		v, err := strconv.Atoi(c)
		if err != nil || v < 0 {
			return set // malformed: leave git's own error alone
		}
		n = v
	}
	for i := 0; i < n; i++ {
		if strings.EqualFold(getenv("GIT_CONFIG_KEY_"+strconv.Itoa(i)), "gpg.ssh.program") {
			return set
		}
	}
	put("GIT_CONFIG_KEY_"+strconv.Itoa(n), "gpg.ssh.program")
	put("GIT_CONFIG_VALUE_"+strconv.Itoa(n), "ssh-keygen")
	put("GIT_CONFIG_COUNT", strconv.Itoa(n+1))
	return set
}

func buildWorkspaceManager(mode, stubRoot string) (workspace.Manager, error) {
	switch mode {
	case "wsp":
		return workspace.NewWsp(), nil
	case "stub":
		root := stubRoot
		if root == "" {
			root = filepath.Join(os.TempDir(), "orch-workspaces")
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, fmt.Errorf("stub workspace root: %w", err)
		}
		return workspace.NewStub(root), nil
	default:
		return nil, fmt.Errorf("unknown --workspace-manager value %q (expected wsp|stub)", mode)
	}
}

// splitList splits a comma-separated flag value, dropping blank entries.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
