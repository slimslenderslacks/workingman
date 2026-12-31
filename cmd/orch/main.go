package main

import (
	"context"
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
	"github.com/slimslenderslacks/work/internal/gui"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/power"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/scheduler"
	"github.com/slimslenderslacks/work/internal/terminal"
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

// usageHeader is what `orch`, `orch help` and `orch --help` print: the
// subcommands main dispatches on.
const usageHeader = `usage: orch daemon --root <dir> [flags] run the daemon, API on its socket (--api=unix), e.g. in the background with &; see orch daemon -h
       orch tui --root <dir>            run only the TUI over a directory
       orch tui --api <api.sock|host:port>  attach the TUI to a running daemon's API (see orch tui -h)
       orch status [--json]             print the running daemon's state snapshot
       orch status --api [--follow]     the same through the daemon's API, then (--follow) its live event stream
       orch setup [--ca-name n|--ca-file f|--no-ca]   prepare ~/.workingman: extra-ca.pem from the keychain, API and post-office tokens
       orch api token [--rotate]        create or rotate the API's bearer token (see --api)
       orch gui-login [--project id]    open the web GUI, logged in (needs --api=loopback)
       orch catchup <project-path>      fire a behind project's schedule once, now (used by sleepy-head)
       orch session prompt <id> [text]  send a prompt into a live agent session (e.g. resume one stalled after an API error)
       orch harness ls|check <name>     list the harness registry (images, prewarm state, last check); check a harness in a throwaway sandbox
       orch toolchain key|show|build    resolve, inspect or build a workspace's toolchain image (see orch toolchain -h)
       orch prompts <subcommand>        export, check, which, diff, render, show and reload the agent prompt templates (see orch prompts -h)
       orch concierge [--api <addr>]    chat with the sandbox-concierge agent, which opens interactive sandboxes (see orch concierge -h)
       orch whatsapp <subcommand>       set up and check the WhatsApp channel (see docs/how-to/channels.md)
       orch signal <subcommand>         set up and check the Signal channel (see docs/how-to/channels.md)
       orch slack <subcommand>          set up and check the Slack channel (see docs/how-to/channels.md)
       orch service status|uninstall    check the brew service (brew services start workingman); remove a retired launchd agent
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

Run "orch <subcommand> -h" for a subcommand's flags.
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
	if len(args) > 0 && args[0] == "gui-login" {
		os.Exit(runGUI(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "catchup" {
		os.Exit(runCatchup(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "session" {
		os.Exit(runSession(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "harness" {
		os.Exit(runHarness(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "toolchain" {
		os.Exit(runToolchain(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "prompts" {
		os.Exit(runPrompts(args[1:], os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "concierge" {
		os.Exit(runConcierge(args[1:], os.Stderr))
	}
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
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
	daemonArgs, code := bareCommand(args, os.Stdout, os.Stderr)
	if daemonArgs == nil {
		os.Exit(code)
	}
	runDaemonCommand(daemonArgs)
}

// bareCommand handles `orch` with no subcommand. With no arguments it prints
// the usage. The daemon+TUI mode that used to live here is gone: a bare
// invocation with --headless (as in launchd plists installed by the retired
// `orch service install`) warns and returns the arguments to run as
// `orch daemon`, --headless stripped; a leading word that is no subcommand
// is an unknown command; anything else is an error. A nil result means exit
// with the returned code.
func bareCommand(args []string, stdout, stderr io.Writer) ([]string, int) {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageHeader)
		return nil, 0
	}
	if rest, headless := stripHeadless(args); headless {
		fmt.Fprintln(stderr, "orch: warning: `orch --headless` is deprecated, running as `orch daemon` (a launchd agent from the retired `orch service install`? remove it with `orch service uninstall` and use `brew services start workingman`)")
		return rest, 0
	}
	if !strings.HasPrefix(args[0], "-") {
		fmt.Fprintf(stderr, "orch: unknown command %q (see `orch help`)\n", args[0])
		return nil, 2
	}
	fmt.Fprintln(stderr, "orch: the integrated daemon+TUI mode was removed; run `orch daemon --root <dir> ...` and attach with `orch tui` or `orch gui-login` (see `orch help`)")
	return nil, 2
}

// stripHeadless removes --headless (or -headless, =true) from the flags in
// args, those before any "--", and reports whether there was one.
func stripHeadless(args []string) ([]string, bool) {
	rest := make([]string, 0, len(args))
	headless := false
	for i, a := range args {
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch a {
		case "-headless", "--headless", "-headless=true", "--headless=true":
			headless = true
		default:
			rest = append(rest, a)
		}
	}
	return rest, headless
}

// serveDaemon runs the daemon the flags describe, detached from the terminal
// (see prepareBackground) with its log output in daemon.log.
func serveDaemon(o *daemonFlags) {
	apiCfg, err := apiConfigFor(o.apiMode, o.apiListen, o.sessionsRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orch: %v\n", err)
		os.Exit(2)
	}
	if err := checkBackgroundAPI(apiCfg, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "orch daemon: %v\n", err)
		os.Exit(1)
	}
	prepareBackground()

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

	// Commit signing relies on the private ssh-agent that service.sh
	// (workingman-service) starts and exports as SSH_AUTH_SOCK. We never redirect it: if it is unset or is
	// the macOS launchd agent (no signing key), warn loudly instead.
	if sshAgentUnusable(os.Getenv("SSH_AUTH_SOCK")) {
		a.Log("ssh_auth_sock_unusable",
			"path", os.Getenv("SSH_AUTH_SOCK"),
			"detail", "SSH_AUTH_SOCK is unset or the macOS launchd agent; commit signing will fail — run orch through workingman-service (brew services start workingman) so it runs with the private ssh-agent")
	} else {
		// A host-side signature must use the private agent too, never
		// 1Password's: see pinHostGitSigningProgram. The ssh transport of
		// host git (hostgit, and wsp's clones/fetches) is pinned per repo by
		// installHostGitSSHPolicy, not process-wide.
		for _, kv := range pinHostGitSigningProgram(os.Getenv, os.Setenv) {
			a.Log("host_git_env", "set", kv)
		}
	}
	installHostGitSSHPolicy(o, a)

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
	// TUI's :session/:orch/:workspace, the concierge's ix- sandboxes — open in a
	// new tab of the user's terminal. The terminal is resolved each time a tab is
	// needed, by the daemon once it exists (tabs.Resolve below): the terminal the
	// attached TUI reported, else the daemon's environment, else
	// ~/.config/workingman/settings.yaml. So an unknown terminal only fails the
	// launch that needs one.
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
		// Sandboxes sign atko* repos with the atko identity: the same org
		// rule as the host-git push transport (installHostGitSSHPolicy).
		SigningOrgs: o.sshOCMOrgs,

		WorkingmanAgentMCPStatic: !o.workingmanMCPDynamic,
	}
	a.Log("mcp_gateway_config", "url", r.MCPGatewayURL, "default_servers", strings.Join(r.MCPGatewayServers, ","), "static", strconv.FormatBool(r.MCPGatewayStatic),
		"workingman_agent_dynamic", strconv.FormatBool(r.MCPGatewayDynamic(agent.WorkingmanAgent)))

	// In ACP mode (--acp-image or --acp-kit), non-interactive agents (planning/task/commit/
	// archive) are launched as acp-wrapper-backed ACP sessions rather than
	// terminal tabs running `sbx exec claude -p`. The wrapper is a host process: its
	// stderr (diagnostics) goes to a log file of its own. The wolf also runs as a (persistent) ACP session unless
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
		r.CodexImage = o.codexImage
		harnessesPath, err := harnessesFilePath(o.harnessesFile, os.Getenv)
		if err != nil {
			log.Fatalf("orch: --harnesses-file: %v", err)
		}
		r.HarnessFile = runner.NewHarnessFile(harnessesPath, a.Log)
		r.Prewarm = o.prewarm
		if o.dynamicToolchains {
			b, err := newToolchainBuilder(o)
			if err != nil {
				log.Fatalf("orch: --dynamic-toolchains: %v", err)
			}
			r.DynamicToolchains, r.Toolchains, r.ToolchainTimeout = true, b, o.toolchainTimeout
		}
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
		apiCfg.Web = gui.Handler()
		dopts = append(dopts, daemon.WithAPI(apiCfg))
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
			BaseURL:     r.MCPGatewayURL,
			StateDir:    daemon.ReviewGatewayStateDir(mcpgateway.StateDir(gwRoot)),
			AgentServer: o.reviewGitHubMCP,
		}))
	}
	pcfg, err := o.promptsConfig(os.Getenv)
	if err != nil {
		log.Fatalf("orch: --prompts-dir: %v", err)
	}
	if pcfg.HistoryDir, err = prompts.DefaultHistoryRoot(); err != nil {
		log.Fatalf("orch: prompt history: %v", err)
	}
	dopts = append(dopts, daemon.WithPrompts(pcfg))
	agentsDir, err := agentsDirPath(o.agentsDir, os.Getenv)
	if err != nil {
		log.Fatalf("orch: --agents-dir: %v", err)
	}
	// Like the default prompts dir, the default agents dir is used when it
	// exists: an agents dir may not overlap a --root.
	if o.agentsDir != "" || isDir(agentsDir) {
		dopts = append(dopts, daemon.WithDeclaredKinds(daemon.DeclaredKindsConfig{Dir: agentsDir}))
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
	issueRepos, err := githubIssueRepos(o.githubRepos)
	if err != nil {
		log.Fatalf("orch: %v", err)
	}
	if on, why := githubIssueAgentEnabled(o.githubIssueMode, acp, issueRepos, strings.TrimSpace(o.mcpGatewayURL) != ""); on {
		dopts = append(dopts, daemon.WithGithubIssueAgent(daemon.GithubIssueAgentConfig{
			Repos:    issueRepos,
			AuditLog: absPath(o.auditPath),
		}))
		a.Log("github_issue_agent_flag", "enabled", "true", "why", why, "repos", strings.Join(issueRepos, ","))
	} else {
		if o.githubIssueMode == workingmanOn {
			log.Fatalf("%s", why)
		}
		a.Log("github_issue_agent_flag", "enabled", "false", "why", why)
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
	// Every daemon tab (the runner's wolf and :session tabs, concierge and
	// interactive launches, which all go through r.Launcher) resolves its
	// terminal through the daemon: TUI-reported first, audited, and recorded in
	// the snapshot.
	tabs.Resolve = d.ResolveTerminal

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	ch.start(ctx, a, d)

	a.Log("daemon_start",
		"pid", fmt.Sprintf("%d", os.Getpid()),
		"workspace_manager", o.workspaceMode,
		"roots", strings.Join(o.roots, ","),
		// Only the daemon's own environment: tabs prefer the terminal an
		// attached TUI reports (see the terminal_resolved events).
		"terminal_env", terminal.Detect(os.Getenv),
		"acp_kit", o.acpKit,
		"acp_image", o.acpImage,
		"codex_image", o.codexImage,
		"wolf_host", fmt.Sprintf("%t", o.wolfHost),
		"require_ac", fmt.Sprintf("%t", o.requireAC),
		"state_file", stateFilePath,
		"api", string(apiCfg.Mode),
	)

	// Nobody may be watching stderr once the terminal is gone: send log
	// output to daemon.log after saying where to find the daemon. acp-wrappers
	// append their `sandbox lifecycle:` lines there too, so a task sandbox's
	// bring-up reads as one trace (internal/lifecycle).
	logPath, logFile := openDaemonLog(o.auditPath)
	defer logFile.Close()
	restoreLog := redirectStdlibLog(logFile)
	defer restoreLog()
	r.LifecycleLog = logPath
	fmt.Fprintln(os.Stderr, daemonStartLine(os.Getpid(), apiCfg, logPath))
	if err := d.Run(ctx); err != nil {
		ch.stop(a)
		a.Log("daemon_error", "err", err.Error())
		restoreLog()
		log.Fatal(err)
	}
	ch.stop(a)
	a.Log("daemon_stop")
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

// installHostGitSSHPolicy pins the ssh transport of the daemon's own git
// (hostgit: pushes, ls-remote) per repo org: ocm for --ssh-ocm-orgs, the
// private agent's default identity for the rest. It is installed whether or
// not the agent is usable, so that with no agent non-ocm pushes fail with
// "no daemon ssh-agent" instead of reaching 1Password through plain ssh.
func installHostGitSSHPolicy(o *daemonFlags, a *audit.Logger) {
	cfg := sshPolicyConfig{
		OCMOrgs:    o.sshOCMOrgs,
		OCMBin:     o.sshOCMBin,
		OCMVariant: o.sshOCMVariant,
		DefaultPub: os.Getenv("ORCH_SSH_DEFAULT_PUB"),
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); !sshAgentUnusable(sock) {
		cfg.AgentSock = sock
	}
	p, err := buildSSHPolicy(cfg)
	if err != nil {
		log.Fatalf("orch: %v", err)
	}
	if p.OCM.Err != nil {
		a.Log("host_git_ssh_ocm_missing", "bin", o.sshOCMBin, "orgs", o.sshOCMOrgs, "detail", p.OCM.Err.Error())
	}
	if err := hostgit.SetPolicy(p.Policy()); err != nil {
		log.Fatalf("orch: %v", err)
	}
	a.Log("host_git_ssh", p.auditFields()...)
}

// sshAgentUnusable reports whether current is an SSH_AUTH_SOCK that cannot
// hold the signing key: unset, or the macOS system (launchd) agent a GUI/login
// shell inherits. Any other value is assumed to be the private agent.
func sshAgentUnusable(current string) bool {
	return current == "" || strings.Contains(current, "com.apple.launchd")
}

// pinHostGitSigningProgram forces gpg.ssh.program to ssh-keygen (appended
// via GIT_CONFIG_COUNT/KEY_n/VALUE_n) for every host-side git the daemon
// spawns, so a host-side signed commit or tag never runs 1Password's
// op-ssh-sign; ssh-keygen signs through SSH_AUTH_SOCK, i.e. the private agent.
// Only gpg.ssh.program is set — not user.signingkey/gpg.format/commit.gpgsign,
// which gitsign.Resolve reads to decide whether sandboxes sign.
//
// It deliberately leaves GIT_SSH_COMMAND alone: a process-wide one would beat
// gitconfig-okta's `core.sshCommand = ocm handler ssh`, sending wsp's atko
// clones around ocm. Each wsp invocation carries its repos' transport
// instead (workspace.WspManager), and hostgit pins its own.
//
// Callers only invoke it when SSH_AUTH_SOCK is the private agent. It returns
// the KEY=VALUE pairs it set, for the audit log.
func pinHostGitSigningProgram(getenv func(string) string, setenv func(string, string) error) []string {
	var set []string
	put := func(k, v string) {
		if setenv(k, v) == nil {
			set = append(set, k+"="+v)
		}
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
