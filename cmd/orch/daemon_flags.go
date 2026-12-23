package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// daemonFlags is the flag set of `orch daemon`.
type daemonFlags struct {
	roots                rootsFlag
	auditPath            string
	workspaceMode        string
	stubRoot             string
	acpKit               string
	acpImage             string
	codexImage           string
	harnessesFile        string
	extraCACerts         string
	acpWrapper           string
	sessionsRoot         string
	wolfHost             bool
	wolfUnblockGrace     time.Duration
	wolfIdleTimeout      time.Duration
	channelsConfig       string
	workingmanMode       workingmanFlag
	stepUpMode           workingmanFlag
	prewarm              bool
	conciergeMode        workingmanFlag
	conciergeDir         string
	conciergeRoots       stringList
	conciergeMaxPerHour  int
	mcpGatewayURL        string
	mcpGatewayStatic     bool
	workingmanMCPDynamic bool
	mcpGatewayServers    string
	reviewGitHubMCP      string
	stateFile            string
	maxParallelTasks     int
	apiMode              string
	apiListen            string
	requireAC            bool
	sshOCMOrgs           string
	sshOCMBin            string
	sshOCMVariant        string

	// apiExplicit reports whether --api was given on the command line, as
	// opposed to left at its default.
	apiExplicit bool
}

// defineDaemonFlags registers the daemon flags on fs.
func defineDaemonFlags(fs *flag.FlagSet) *daemonFlags {
	o := &daemonFlags{}
	fs.Var(&o.roots, "root", "directory to watch (repeatable)")
	fs.StringVar(&o.auditPath, "audit-log", "logs/audit.log", "path to the audit log")
	fs.StringVar(&o.workspaceMode, "workspace-manager", "wsp", `workspace manager: "wsp" (real) or "stub" (test/dev)`)
	fs.StringVar(&o.stubRoot, "stub-workspace-root", "", `when --workspace-manager=stub, directory where workspaces are created (default: $TMPDIR/orch-workspaces)`)
	fs.StringVar(&o.acpKit, "acp-kit", "", "optional sbx kit layered onto every ACP sandbox at create time (a local kit dir or published ref). Not needed with --acp-image, whose image already has the ACP entrypoint; with no --acp-image it installs that entrypoint onto the stock claude template. Setting either flag turns ACP mode on")
	fs.StringVar(&o.acpImage, "acp-image", "", "prebuilt container image every ACP sandbox is created from, passed to `sbx create -t`, e.g. slimslenderslacks/claude-code-acp:0.90.0 (which bakes the ACP bridge and its claude-acp-client entrypoint). When set (or --acp-kit is), the planning/task/commit agents, the wolf and the workingman agent launch as acp-wrapper-backed ACP sessions instead of in terminal tabs running 'sbx exec claude -p'")
	fs.StringVar(&o.codexImage, "codex-image", runner.DefaultCodexImage, "image of the opt-in codex-acp harness (OpenAI Codex): a task's `harness: codex-acp` or a concierge request for it creates its sandbox with `sbx create codex -t <image>` and runs acp-kit's codex-acp-client (ACP sessions, via `acp-wrapper --agent codex`) or its `codex` shim (concierge tabs). Only used in ACP mode (--acp-image or --acp-kit)")
	fs.StringVar(&o.harnessesFile, "harnesses-file", "", "the harness registry file: harnesses beyond the claude-acp and codex-acp built-ins, each a name, agent (claude or codex), image, kit, description and tools, that a task's `harness:` or a concierge request may name (default ~/.config/workingman/harnesses.yaml, honouring $XDG_CONFIG_HOME). Re-read when it changes; an invalid file is logged as harness_registry_invalid and the last good entries are kept. A missing file adds nothing. Only used in ACP mode (--acp-image or --acp-kit). See docs/proposals/agent-extensibility.md I.1")
	fs.StringVar(&o.extraCACerts, "extra-ca-certs", os.Getenv(sbx.ExtraCAEnv), "PEM bundle of extra CAs every sandbox must trust, for a laptop whose VPN re-signs HTTPS with a corporate root (default $WORKINGMAN_EXTRA_CA_CERTS). Validated at startup: orch exits if the file is unreadable or holds no PEM certificate, and warns (subject + notAfter) about expired certs. Passed to every sandbox-creating path; empty changes nothing. See docs/explanation/sandbox-custom-ca.md")
	fs.StringVar(&o.acpWrapper, "acp-wrapper", "", "path to the acp-wrapper binary (default: acp-wrapper on PATH)")
	fs.StringVar(&o.sessionsRoot, "sessions-root", "", "root dir holding per-session dirs for ACP agents (default ~/.workingman/sessions)")
	fs.BoolVar(&o.wolfHost, "wolf-host", false, "escape hatch: run the wolf agent in a new terminal tab directly on the host (full host access, no sandbox, only reachable from that tab) instead of as a persistent ACP session in its own sandbox. Only matters in ACP mode (--acp-image or --acp-kit)")
	fs.DurationVar(&o.wolfUnblockGrace, "wolf-unblock-grace", 0, "how long an ACP wolf lingers after its project leaves status:blocked before its conversation is ended (0 = default 2m, negative = never end on unblock)")
	fs.DurationVar(&o.wolfIdleTimeout, "wolf-idle-timeout", 0, "end an ACP wolf after this long with no ACP traffic (0 = default 24h, negative = never)")
	fs.StringVar(&o.channelsConfig, "channels-config", "", "messaging-channels config (default ~/.workingman/channels.yaml, or $WORKINGMAN_CHANNELS_CONFIG). A missing file disables channels and the daemon behaves exactly as without them")
	fs.Var(&o.workingmanMode, "workingman-agent", `run the workingman agent: a persistent assistant in its own sandbox that answers questions about the orch state and, on request, edits the orch roots (projects, tasks, intake). "auto" (default) turns it on in ACP mode (--acp-image or --acp-kit), with or without channels; --workingman-agent / =on forces it on (requires ACP mode); =off disables it`)
	fs.Var(&o.stepUpMode, "step-up-agent", `run the Step-Up agent: a persistent agent in its own sandbox that takes other agents' requests for more sandbox capability (such as a network route) through post-office, asks the operator and replies. "auto" (default) turns it on in ACP mode (--acp-image or --acp-kit) when post-office answers on `+postoffice.DefaultAddr+`; --step-up-agent / =on forces it on (requires ACP mode); =off disables it`)
	fs.BoolVar(&o.prewarm, "prewarm-image", os.Getenv("WORKINGMAN_PREWARM_IMAGE") != "0", "at startup, in the background and one at a time, pull every harness registry image (--acp-image, --codex-image and the --harnesses-file entries) that `sbx template ls` does not list into sbx's image store (with a throwaway `sbx create`), so the first sandbox launch after a new image tag does not wait for the pull; an entry with `prewarm: false` opts out (default true; false when $WORKINGMAN_PREWARM_IMAGE=0). See orch harness ls")
	fs.Var(&o.conciergeMode, "concierge", `enable the sandbox-concierge agent: summoned with :concierge in the TUI or `+"`orch concierge`"+`, it comes up as an ACP tab and helps build interactive sandboxes (harness, model, MCPs, directories) that open in new terminal tabs. "auto" (default) turns it on in ACP mode (--acp-image or --acp-kit); --concierge / =on forces it on (requires ACP mode); =off disables it. See docs/research/concierge.md`)
	fs.StringVar(&o.conciergeDir, "concierge-dir", "", "the concierge's request/result directory (default <sessions-root>/../concierge); must be outside every --root")
	fs.Var(&o.conciergeRoots, "concierge-dir-root", "host directory a concierge-launched sandbox may mount from (repeatable)")
	fs.IntVar(&o.conciergeMaxPerHour, "concierge-max-per-hour", 0, "cap on sandboxes the concierge may launch per hour (default 6)")
	fs.StringVar(&o.mcpGatewayURL, "mcp-gateway-url", os.Getenv("WORKINGMAN_MCP_GATEWAY_URL"), "base URL of the host's codemode gateway, e.g. http://localhost:3333 (default $WORKINGMAN_MCP_GATEWAY_URL). When set, every sandbox gets its own sub-gateway (POST /gateways) over the task's static_mcps — or --mcp-gateway-servers when a task names none — exposed inside it as MCP_URL (localhost rewritten to host.docker.internal), with the gateway's port allowed in its network policy; the gateway is DELETEd when the sandbox is removed. Empty disables the gateway (and MCP_URL)")
	fs.BoolVar(&o.mcpGatewayStatic, "mcp-gateway-static", os.Getenv("WORKINGMAN_MCP_GATEWAY_STATIC") == "1", "give no sandbox a dynamic gateway (default false, or true when $WORKINGMAN_MCP_GATEWAY_STATIC=1). By default the wolf and task agents' gateways are dynamic: they also serve mcp-find and mcp-add over the whole catalog")
	fs.BoolVar(&o.workingmanMCPDynamic, "workingman-agent-mcp-dynamic", os.Getenv("WORKINGMAN_AGENT_MCP_DYNAMIC") != "0", "give the workingman agent a dynamic gateway: --mcp-gateway-servers plus mcp-find and mcp-add over the whole catalog, so it can attach servers such as Slack mid-session (default true; false when $WORKINGMAN_AGENT_MCP_DYNAMIC=0). --mcp-gateway-static overrides it")
	fs.StringVar(&o.mcpGatewayServers, "mcp-gateway-servers", os.Getenv("WORKINGMAN_MCP_GATEWAY_SERVERS"), "comma-separated catalog server names requested for a sandbox's gateway when its task has no static_mcps (default $WORKINGMAN_MCP_GATEWAY_SERVERS). Empty means such sandboxes get no gateway")
	fs.StringVar(&o.reviewGitHubMCP, "review-github-mcp", os.Getenv("WORKINGMAN_REVIEW_GITHUB_MCP"), `catalog server the review agent's gateway is minted over instead of "github" (default $WORKINGMAN_REVIEW_GITHUB_MCP), e.g. a restricted github entry that serves only the pull-request and actions tools it needs. See docs/explanation/mcp-gateway.md, "Review agent GitHub access"`)
	fs.StringVar(&o.stateFile, "state-file", "", `where the daemon publishes its runtime-state snapshot (JSON, atomic writes) for external readers such as the workingman agent. Must be outside every --root. Default: <sessions-root>/../state/snapshot.json; "off" disables`)
	fs.IntVar(&o.maxParallelTasks, "max-parallel-tasks", 0, "cap on task agents running at once across all projects (each is a sandbox plus a model session); a project still runs at most its own max_parallel_tasks. Commit, planning, review and wolf agents do not count. 0 means no cap")
	fs.StringVar(&o.apiMode, "api", "unix", `serve the HTTP API from the daemon process: "unix" (a socket, ~/.workingman/api.sock, mode 0600; what orch tui attaches to), "loopback" (TCP, 127.0.0.1:7078, which also serves the web GUI; see orch gui) or "off" (nothing can attach). Requests need the bearer token from ~/.workingman/api/token (see orch api token). A failure to listen is logged as api_listen_error and the daemon runs on without the API. See docs/proposals/workingman-gui.md §A.6`)
	fs.StringVar(&o.apiListen, "api-listen", "", `where the API listens: a socket path with --api=unix, or a loopback host:port with --api=loopback (non-loopback addresses are refused; port 0 picks one and records it in ~/.workingman/api.json)`)
	fs.BoolVar(&o.requireAC, "require-ac", false, "pause dispatching new work and cron firings while the laptop is on battery (macOS, via pmset), resuming on AC; skipped cron ticks are recorded as missed. No-op off macOS")
	fs.StringVar(&o.sshOCMOrgs, "ssh-ocm-orgs", hostgit.DefaultOCMOrgs, "comma-separated GitHub org globs (path.Match, case-insensitive) whose repos the daemon's host-side git reaches through --ssh-ocm-bin, and whose commits sandboxes sign with the agent's atko identity; every other repo goes through the daemon's private ssh-agent, pinned to its default identity, and signs with that. There is no fallback between the two")
	fs.StringVar(&o.sshOCMBin, "ssh-ocm-bin", "/usr/local/bin/ocm", "the ocm binary run as `<bin> handler ssh` for --ssh-ocm-orgs repos (a bare name is looked up on PATH). Resolved at startup; if it is missing, host_git_ssh_ocm_missing is logged and only those repos' pushes fail")
	fs.StringVar(&o.sshOCMVariant, "ssh-ocm-variant", "ssh", `GIT_SSH_VARIANT for the ocm transport: "ssh" (git passes OpenSSH options) or "simple" (host and command only)`)
	return o
}

// parseDaemonFlags parses the flags of `orch daemon`. Usage and parse errors
// go to out. A returned flag.ErrHelp means -h was asked for and the usage was
// printed.
func parseDaemonFlags(args []string, out io.Writer) (*daemonFlags, error) {
	fs := flag.NewFlagSet("orch daemon", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), daemonUsageHeader)
		fs.PrintDefaults()
	}
	o := defineDaemonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(out, "orch daemon: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return nil, errors.New("unexpected arguments")
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "api" {
			o.apiExplicit = true
		}
	})
	if len(o.roots) == 0 {
		fmt.Fprintln(out, "at least one --root is required")
		fs.Usage()
		return nil, errors.New("no --root")
	}
	return o, nil
}

// mustParseDaemonFlags is parseDaemonFlags with the flag package's
// ExitOnError behaviour: exit 0 after -h, 2 on any other error.
func mustParseDaemonFlags(args []string) *daemonFlags {
	o, err := parseDaemonFlags(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if err != nil {
		os.Exit(2)
	}
	return o
}

// harnessesFilePath is the harness registry file: flag when set, else
// ~/.config/workingman/harnesses.yaml, honouring XDG_CONFIG_HOME.
func harnessesFilePath(flag string, getenv func(string) string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "workingman", "harnesses.yaml"), nil
	}
	home := getenv("HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("harnesses file: home dir: %w", err)
		}
		home = h
	}
	return filepath.Join(home, ".config", "workingman", "harnesses.yaml"), nil
}
