// Command acp-wrapper launches a sandboxed Claude Code (or, with --agent codex,
// OpenAI Codex) agent as an ACP client and exposes it to the workingman TUI over
// a per-session unix socket.
//
// It creates (idempotently) an sbx claude sandbox from the prebuilt ACP image,
// execs the image's claude-acp-client entrypoint inside it — which
// speaks the Agent Client Protocol over stdio — and serves a
// <sessions-root>/<session-id>/agent.sock that the TUI connects to. The socket
// bridges the TUI to the sandboxed ACP client's stdio: prompts in, streamed ACP
// responses out.
//
// Usage:
//
//	acp-wrapper \
//	  --session-id <id> \
//	  --template slimslenderslacks/claude-code-acp:0.90.0 \
//	  --workspace /host/path/to/repo
//
// With --agent codex it creates an sbx codex sandbox instead (`sbx create
// codex`), from acp-kit's Codex image, and execs its codex-acp-client
// entrypoint; --model then sets CODEX_MODEL:
//
//	acp-wrapper \
//	  --session-id <id> \
//	  --agent codex \
//	  --template docker.io/slimslenderslacks/codex-acp:0.1.0 \
//	  --workspace /host/path/to/repo
//
// One acp-wrapper process backs one ACP session; the daemon spawns one per
// non-interactive claude session.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/acpwrapper"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/policy"
)

// logSigningStatus records, in this session's acp-wrapper log, whether the
// sandboxed agent will SSH-sign commits, and with which key per repo. It
// exists because a signing drop is otherwise silent — `git commit` still
// succeeds, just unsigned — so the symptom (unsigned commits) shows up long
// after the cause. The line is prefixed with the session id so it's greppable
// per session. The DISABLED case names what is missing, and flags the
// specific asymmetry we hit in the field: a resolvable identity but
// unresolved signing.
func logSigningStatus(sessionID string, haveIdentity bool, c gitsign.Config, k gitsign.Keys, repos []gitsign.Repo, s gitsign.Signing) {
	source := "host git config"
	if k.Contract {
		source = "agent identities"
	}
	if s.Enabled() {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: commit signing ENABLED (ssh, keys from %s): %s\n",
			sessionID, source, signingSummary(k, repos))
		return
	}
	var msg string
	if !k.On {
		msg = fmt.Sprintf(
			"acp-wrapper: session %s: commit signing DISABLED — commits will be UNSIGNED "+
				"(gpg.format=%q commit.gpgsign=%q, read from global git config)",
			sessionID, c.Format, c.GpgSign)
	} else {
		msg = fmt.Sprintf(
			"acp-wrapper: session %s: commit signing DISABLED — commits will be UNSIGNED "+
				"(no signing key from %s for: %s)",
			sessionID, source, signingSummary(k, repos))
	}
	if haveIdentity {
		msg += " — note: git identity DID resolve but signing did not"
	}
	fmt.Fprintln(os.Stderr, msg)
}

// signingSummary is "<org>/<name>=<fingerprint>" per repo (or the session's
// one key when there are none), "unsigned" for a repo with no key.
func signingSummary(k gitsign.Keys, repos []gitsign.Repo) string {
	fp := func(key string) string {
		if key == "" {
			return "unsigned"
		}
		return gitsign.Fingerprint(key)
	}
	if len(repos) == 0 {
		return "default=" + fp(k.KeyFor("", ""))
	}
	parts := make([]string, len(repos))
	for i, r := range repos {
		parts[i] = r.Org + "/" + r.Name + "=" + fp(k.KeyFor(r.Org, r.URL()))
	}
	return strings.Join(parts, " ")
}

// signingReposFlag collects repeatable --signing-repo values
// (<org>/<name>=<git dir>).
type signingReposFlag []gitsign.Repo

func (f *signingReposFlag) String() string {
	parts := make([]string, len(*f))
	for i, r := range *f {
		parts[i] = r.String()
	}
	return strings.Join(parts, ",")
}

func (f *signingReposFlag) Set(s string) error {
	r, err := gitsign.ParseRepo(s)
	if err != nil {
		return err
	}
	*f = append(*f, r)
	return nil
}

// workspacesFlag collects repeatable --workspace values, resolving each to an
// absolute host path (the sandbox bind-mounts host paths at their native path).
type workspacesFlag []string

func (w *workspacesFlag) String() string { return strings.Join(*w, ",") }
func (w *workspacesFlag) Set(s string) error {
	// A trailing ":ro" asks for a read-only mount; resolve only the path part.
	path, ro := acpwrapper.SplitMount(s)
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	*w = append(*w, acpwrapper.JoinMount(abs, ro))
	return nil
}

// namesFlag collects repeatable name values (--mcp-server), skipping blanks.
type namesFlag []string

func (m *namesFlag) String() string { return strings.Join(*m, ",") }
func (m *namesFlag) Set(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	*m = append(*m, s)
	return nil
}

// policiesFlag collects repeatable --policy values. Each value is the
// encoded form "<action>:<type>:<resource>" (see policy.Rule.Encode); we
// decode here so a typo surfaces at flag parse time, not deep inside
// ensureSandbox after `sbx create`.
type policiesFlag []policy.Rule

func (p *policiesFlag) String() string {
	parts := make([]string, len(*p))
	for i, r := range *p {
		parts[i] = r.Encode()
	}
	return strings.Join(parts, ",")
}

func (p *policiesFlag) Set(s string) error {
	r, err := policy.Decode(s)
	if err != nil {
		return err
	}
	*p = append(*p, r)
	return nil
}

func main() {
	fs := flag.NewFlagSet("acp-wrapper", flag.ExitOnError)
	sessionID := fs.String("session-id", "", "unique session id; names the session dir and (by default) the sandbox (required)")
	sessionsRoot := fs.String("sessions-root", "", "root dir holding per-session dirs (default ~/.workingman/sessions)")
	sandboxName := fs.String("sandbox", "", "sbx sandbox name (default acp-<session-id>)")
	agentName := fs.String("agent", string(acpwrapper.AgentClaude), "ACP agent the sandbox runs: claude (`sbx create claude`, claude-acp-client, the slimslenderslacks/claude-code-acp image) or codex (`sbx create codex`, codex-acp-client, the slimslenderslacks/codex-acp image); --template should be that agent's image")
	kitPath := fs.String("kit", "", "optional sbx kit to layer onto the claude sandbox: a local kit dir or published ref. Not needed with --template, whose image already has claude-acp-client; required without it")
	templateImage := fs.String("template", "", "prebuilt container image to create the sandbox from, passed as `sbx create -t` (default: the stock claude template). Point it at the prebuilt ACP image (slimslenderslacks/claude-code-acp:<version>), which bakes the ACP bridge and claude-acp-client; --kit, if given, is applied on top")
	extraCACerts := fs.String("extra-ca-certs", "", "PEM bundle of extra CAs (e.g. a TLS-inspecting VPN's root) the sandbox must trust; re-read and validated on every launch, which fails if the file is unreadable or holds no PEM certificate (expired certs only warn). Empty (the default) changes nothing. See docs/explanation/sandbox-custom-ca.md")
	sbxPath := fs.String("sbx", "", "path to the sbx binary (default: sbx on PATH)")
	exitWhenEmpty := fs.Bool("exit-when-empty", false, "shut down once the last connected TUI disconnects (after at least one has connected); used by orch's autonomous single-turn flow")
	persistent := fs.Bool("persistent", false, "conversational session (the wolf): keep the agent running when clients disconnect; end only when the agent exits, --unblock-grace / --idle-timeout fire, or the wrapper is signalled. Mutually exclusive with --exit-when-empty")
	unblockGrace := fs.Duration("unblock-grace", 0, "with --persistent and --project-path: end the session once the project has not been status:blocked for this long (0 disables)")
	idleTimeout := fs.Duration("idle-timeout", 0, "with --persistent: end the session after this long with no ACP traffic in either direction (0 disables)")
	taskPath := fs.String("task-path", "", "path to the task's YAML file; when set, its final status is re-read on exit to decide whether to keep the sandbox for debugging")
	projectPath := fs.String("project-path", "", "path to the project.yaml driving this session; recorded into session.json so a restarting daemon can reconcile session tracking")
	kind := fs.String("kind", "", "agent.Kind string (project, planning, task, commit, archive, ...) this session is running; recorded into session.json alongside --project-path")
	saveSandbox := fs.Bool("save-sandbox", false, "keep the sandbox when the agent exits instead of removing it with `sbx rm --force` (the task's save_sandbox override)")
	model := fs.String("model", "", "model for the agent: for claude an alias like opus/sonnet/haiku or a full model id, set as ANTHROPIC_MODEL inside the sandbox (default: claude's own default); for codex a model id the LLM gateway serves, set as CODEX_MODEL (default: codex-acp-client's)")
	var workspaces workspacesFlag
	fs.Var(&workspaces, "workspace", "host path to mount into the sandbox; the first is the ACP client cwd and must be writable; a trailing :ro mounts a path read-only (repeatable, at least one required)")
	mcpGatewayURL := fs.String("mcp-gateway-url", "", "base URL of the host's standalone-codemode gateway (e.g. http://localhost:3333). When set with at least one --mcp-server, the wrapper POSTs /gateways to mint a per-sandbox gateway, sets MCP_URL to it inside the sandbox, allows the gateway's port in the sandbox network policy, and DELETEs the gateway when the sandbox is removed")
	var mcpServers namesFlag
	fs.Var(&mcpServers, "mcp-server", "catalog server name to request from the per-sandbox MCP gateway (repeatable)")
	mcpDynamic := fs.Bool("mcp-dynamic", false, "ask for a dynamic per-sandbox MCP gateway: it also serves mcp-find and mcp-add over the whole catalog, so the agent can find and attach servers beyond --mcp-server")
	mcpGatewayWait := fs.Duration("mcp-gateway-wait", mcpgateway.DefaultReadyTimeout, "how long to wait for a configured --mcp-gateway-url that is not answering /healthz yet (e.g. just restarted) before failing the launch rather than starting the agent without its MCP gateway")
	mcpGatewayState := fs.String("mcp-gateway-state", "", "directory recording each sandbox's MCP gateway so later launches can reuse or delete it (default: <sessions-root>/../gateways)")
	requireOkta := fs.Bool("require-okta-gateway", false, "refuse to run without the okta-gateway MCP server (the persistent workingman agent): recreate an existing sandbox not built from the current --kit/--template, fail when no gateway is configured, and after setup verify inside the sandbox that okta-gateway is registered at MCP_URL and the stock mcp-gateway server is gone — removing the sandbox and failing the launch if not")
	var staticMCPs namesFlag
	fs.Var(&staticMCPs, "static-mcp", "deprecated and ignored: MCP servers now reach the sandbox through the --mcp-gateway-url gateway, not `sbx create --static-mcp`")
	signingOrgs := fs.String("signing-orgs", hostgit.DefaultOCMOrgs, "comma-separated GitHub org globs (path.Match, case-insensitive) whose repos sign with the agent's atko identity; the rest sign with its default identity. orch passes its --ssh-ocm-orgs")
	var signingRepos signingReposFlag
	fs.Var(&signingRepos, "signing-repo", "<org>/<name>=<git dir> of a repo the agent commits in, from project.yaml (repeatable); its org picks its signing key. With repos of both kinds each repo signs with its own key. None: the default identity")
	var policies policiesFlag
	fs.Var(&policies, "policy", "sbx policy rule applied after `sbx create`, encoded as \"<allow|deny>:<network|filesystem>:<resource>\" (repeatable)")
	lifecycleID := fs.String("lifecycle-id", "", "correlation id of the daemon's `sandbox lifecycle:` trace of this launch; the wrapper logs its own phases under it (default: a new trace)")
	lifecycleStart := fs.String("lifecycle-start", "", "RFC 3339 time the daemon picked this launch's request up; the trace's offsets and total count from it")
	lifecycleLog := fs.String("lifecycle-log", "", "file (the daemon's daemon.log) to append the `sandbox lifecycle:` lines to (default: stderr)")
	showVersion := fs.Bool("version", false, "print the version, commit and build date and exit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *showVersion {
		fmt.Fprintln(os.Stdout, versionLine("acp-wrapper"))
		return
	}

	agent, err := acpwrapper.ParseAgent(*agentName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acp-wrapper:", err)
		os.Exit(2)
	}

	var lcStart time.Time
	if *lifecycleStart != "" {
		t, err := time.Parse(time.RFC3339Nano, *lifecycleStart)
		if err != nil {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ignoring bad --lifecycle-start: %v\n", *sessionID, err)
		}
		lcStart = t
	}

	orgs, err := hostgit.ParseOrgGlobs(*signingOrgs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acp-wrapper: --signing-orgs:", err)
		os.Exit(2)
	}
	gitName, gitEmail := gitsign.Identity()
	keys := gitsign.LoadKeys(orgs)
	signing := keys.For(signingRepos)
	logSigningStatus(*sessionID, gitName != "" && gitEmail != "", gitsign.Resolve(), keys, signingRepos, signing)
	cfg := acpwrapper.Config{
		SessionID:     *sessionID,
		SessionsRoot:  *sessionsRoot,
		SandboxName:   *sandboxName,
		Agent:         agent,
		KitPath:       *kitPath,
		TemplateImage: *templateImage,
		ExtraCACerts:  *extraCACerts,
		SbxPath:       *sbxPath,
		Workspaces:    workspaces,
		ExitWhenEmpty: *exitWhenEmpty,
		Persistent:    *persistent,
		UnblockGrace:  *unblockGrace,
		IdleTimeout:   *idleTimeout,
		TaskPath:      *taskPath,
		ProjectPath:   *projectPath,
		Kind:          *kind,
		SaveSandbox:   *saveSandbox,
		Model:         *model,
		MCPGateway: mcpgateway.Manager{
			Client:  mcpgateway.Client{BaseURL: *mcpGatewayURL},
			Store:   mcpgateway.Store{Dir: *mcpGatewayState},
			Servers: mcpServers,
			Dynamic: *mcpDynamic,
			Prefix:  "acp-wrapper: session " + *sessionID + ": mcpgateway: ",
		},
		MCPGatewayReadyTimeout: *mcpGatewayWait,
		RequireOktaGateway:     *requireOkta,
		Policies:               policies,
		GitName:                gitName,
		GitEmail:               gitEmail,
		Signing:                signing,
		LifecycleID:            *lifecycleID,
		LifecycleStart:         lcStart,
		LifecycleLog:           *lifecycleLog,
	}

	if len(staticMCPs) > 0 {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ignoring deprecated --static-mcp %s (use --mcp-server with --mcp-gateway-url)\n", *sessionID, staticMCPs.String())
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := acpwrapper.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "acp-wrapper:", err)
		os.Exit(1)
	}
}
