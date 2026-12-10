package acpwrapper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// SocketName is the unix-domain socket the wrapper creates inside a session
// directory. The TUI connects to <SessionsRoot>/<SessionID>/agent.sock. It is
// aliased from the session package so the layout has one source of truth.
const SocketName = session.SocketName

// LogName is the append-only file inside a session directory where the bridge
// records the raw ACP stream the agent emits (one newline-delimited frame per
// line). The live socket only carries the stream from "now", so this log is what
// lets a TUI that reconnects after a restart replay the session's prior
// assistant output and rebuild its scrollback. Its absolute path is recorded as
// session.Session.LogPath.
const LogName = "stream.log"

// sandboxNamePrefix is prepended to the session id when deriving a sandbox
// name. sbx rejects names containing underscores, so normalize() also rewrites
// any underscores to hyphens.
const sandboxNamePrefix = "acp-"

// Config is everything the wrapper needs to launch a sandboxed ACP client and
// expose it over a session socket. Zero-value fields are filled with defaults
// by normalize(); SessionID has no sensible default and is required, as is
// one of TemplateImage or KitPath.
type Config struct {
	// SessionID uniquely identifies this ACP session. It names the session
	// directory (<SessionsRoot>/<SessionID>) and, by default, the sandbox.
	// Required; must be a single path segment.
	SessionID string

	// SessionsRoot is the parent of every session directory. Defaults to
	// ~/.workingman/sessions.
	SessionsRoot string

	// SandboxName is the sbx sandbox to create/exec into. Defaults to
	// "acp-<SessionID>". Underscores are rewritten to hyphens (sbx rejects
	// them).
	SandboxName string

	// KitPath, when set, is an sbx kit reference passed to `sbx create
	// --kit`: a path to a local kit directory or a published OCI/git
	// reference. Optional when TemplateImage is set, since the prebuilt image
	// already has the ACP bridge and claude-acp-client; without either the
	// sandbox has no claude-acp-client to exec, so normalize rejects that.
	KitPath string

	// TemplateImage, when set, is passed as `sbx create -t <image>` to build the
	// sandbox from a prebuilt image instead of the agent's stock template
	// (docker/sandbox-templates:claude-code-docker). It is the create-time
	// latency fix: acp-kit is a mixin, and a user `--kit` mixin is never
	// embedded into a base image, so its install step — a ~540MB
	// `npm install -g @agentclientprotocol/claude-agent-acp`, almost all of it
	// the claude-agent-sdk's native binaries — otherwise runs on EVERY create.
	// Pointing this at acp-kit's own prebuilt image (its Dockerfile bakes that
	// same install) moves the cost to image-build time.
	//
	// The image is self-sufficient: it bakes claude-agent-acp and the
	// claude-acp-client entrypoint, and claude-acp-client defaults IS_SANDBOX
	// itself, so no kit is needed on top (the kit's npm allowedDomains only
	// served its own install step). A KitPath passed alongside is still
	// layered on; its install step skips the npm work when claude-agent-acp is
	// on PATH but rewrites claude-acp-client, so a stale kit can undo the
	// image's entrypoint.
	//
	// Empty (the default) leaves `sbx create` on the stock template, which
	// then needs KitPath to install the entrypoint.
	TemplateImage string

	// Workspaces are host paths bind-mounted into the sandbox. The first is the
	// primary one: the ACP client's working directory (`sbx exec -w`). At least
	// one is required.
	Workspaces []string

	// SbxPath is the sbx executable. Defaults to "sbx" (resolved on PATH).
	SbxPath string

	// ExtraCACerts, when set, is a PEM bundle of extra CAs (the per-laptop
	// root of a TLS-inspecting VPN) the sandbox must trust; see
	// docs/explanation/sandbox-custom-ca.md. normalize makes it absolute, and Run re-reads
	// and re-validates it (sbx.LoadExtraCA) on every launch, before
	// ensureSandbox, so a refreshed file takes effect without a daemon restart
	// and one that has become invalid fails the launch. Empty (the default)
	// changes nothing.
	ExtraCACerts string

	// ExitWhenEmpty makes the wrapper shut its sandboxed ACP client down
	// (close its stdin) once the last connected TUI disconnects, after at
	// least one client has connected. Set by orch's daemon for the
	// non-interactive autonomous flow: planning/task/commit each run one turn
	// driven by the TUI's watcher, and the wrapper must exit when that turn
	// ends so the daemon's session-end callback dispatches the next stage.
	// Leave false for interactive/long-lived sessions that should survive
	// transient TUI disconnects.
	ExitWhenEmpty bool

	// Persistent makes this a conversational session (the wolf): the opposite
	// of ExitWhenEmpty's one-shot lifecycle. The wrapper does NOT shut the ACP
	// client down when the last connected client leaves — the human (TUI) and
	// other processes (the daemon, a messaging channel) may come and go while
	// the agent keeps its conversation. The session instead ends when the
	// agent itself exits, the wrapper is signalled, or one of the opt-in end
	// conditions below fires. Mutually exclusive with ExitWhenEmpty. Recorded
	// in session.json so watchers know the first completed turn is not the end.
	Persistent bool

	// UnblockGrace, in persistent mode with a ProjectPath, ends the session once
	// the project file has not been `status: blocked` for this long (continuously
	// — a re-block inside the grace resets the clock). It is how an ACP wolf
	// "finishes": the wolf resolves the block by editing project.yaml, then the
	// wrapper closes the conversation after a short grace that lets the wolf
	// finish its closing message. Living in the wrapper (not the daemon) means it
	// still works after a daemon restart, which cannot signal an adopted session.
	// Zero disables.
	UnblockGrace time.Duration

	// IdleTimeout, in persistent mode, ends the session after this long with no
	// ACP traffic in either direction — the backstop for a conversation nobody
	// finished (or for a wrapper whose project file could not be watched). Zero
	// disables.
	IdleTimeout time.Duration

	// TaskPath, when set, is the host path to the task's YAML file. On exit the
	// wrapper re-reads it to decide whether to keep the sandbox: a task left in
	// a failed/blocked state (or still "running" — the agent crashed mid-task)
	// has its sandbox preserved for post-mortem inspection, while a clean
	// success/committed run has it torn down. Empty (planning, which has no
	// single task) means no status-based retention — only SaveSandbox and the
	// shutdown check apply.
	//
	// Also recorded verbatim into session.json (see sessionRecord) so a
	// restarting daemon can find the same task file when reconciling session
	// tracking.
	TaskPath string

	// ProjectPath is the host path to the project.yaml driving this session,
	// and Kind is the agent.Kind string ("project", "planning", "task",
	// "commit", "archive", …) running it. ProjectPath affects nothing about the
	// sandbox or the ACP client; both are recorded into session.json so a
	// restarting daemon can tell which project (and how) to resume dispatching
	// for a session it did not itself launch (see the daemon package's startup
	// reconciliation).
	ProjectPath string
	Kind        string

	// Push is true when this session will `git push` — a commit agent on a
	// push task, or the archive agent — and so needs the ssh push preflight
	// (see pushPreflightError). An ordinary commit agent commits locally and
	// never pushes; its sandbox has no route to the git host's ssh port, so
	// probing it there would abort every ordinary commit.
	Push bool

	// SaveSandbox, when true, makes the wrapper leave the sandbox in place when
	// the agent exits instead of removing it with `sbx rm --force`. It is the
	// task's explicit "keep it" override (task.Task.SaveSandbox), forwarded by
	// the daemon. False by default so per-task sandboxes are cleaned up as tasks
	// complete rather than accumulating across a project's run.
	SaveSandbox bool

	// Model, when set, is passed to the agent as ANTHROPIC_MODEL, which the ACP
	// adapter ranks above settings.json when choosing the session's model. It
	// may be an alias (opus/sonnet/haiku, resolved through the
	// ANTHROPIC_DEFAULT_*_MODEL entries in claudeEnv) or a full model id.
	// Empty leaves claude on its own default.
	Model string

	// MCPGateway mints this sandbox's per-sandbox standalone-codemode
	// gateway (POST /gateways), records it in its Store, and releases it
	// (DELETE /gateways/{id}) when the sandbox is removed. Its zero value
	// (no BaseURL) disables the gateway: no MCP_URL, no extra policy rules.
	// MCP servers no longer reach the sandbox as sbx static MCPs; they are
	// served by this gateway instead (see mcpgateway.Manager).
	MCPGateway mcpgateway.Manager
	// MCPGatewayReadyTimeout is how long Run waits for a configured gateway
	// that is not answering yet before failing the launch; zero means
	// mcpgateway.DefaultReadyTimeout.
	MCPGatewayReadyTimeout time.Duration

	// RequireOktaGateway makes the session refuse to run without its
	// `okta-gateway` MCP server, rather than silently fall back to the stock
	// sbx `mcp-gateway` one. Set for the persistent workingman agent, whose
	// sandbox is reused across daemon restarts: an existing sandbox not built
	// from the current kit and image, or for a different gateway server set
	// or dynamic setting (see harnessDrift), is recreated, a
	// launch with no MCP_URL fails, and a sandbox whose claude-acp-client does
	// not leave okta-gateway registered and mcp-gateway gone
	// (oktaGatewayPreflight) is removed and the launch failed, so the daemon's
	// retry creates it afresh.
	RequireOktaGateway bool

	// Policies are sbx policy rules applied with `sbx policy ...` after the
	// sandbox is created and before any `sbx exec`. On a reused sandbox they
	// are re-applied best-effort, so rules added to the task since the
	// sandbox was created (Step-Up persists the changes it applies to the
	// task's policies:) hold for its next session too. The MCP gateway's
	// allow rules (MCPGateway.PolicyRules) follow them in both cases.
	Policies []policy.Rule

	// GitName / GitEmail are the host user's git identity. When BOTH are set,
	// execArgs injects them into `sbx exec` as GIT_AUTHOR_NAME/GIT_AUTHOR_EMAIL
	// and GIT_COMMITTER_NAME/GIT_COMMITTER_EMAIL, so the sandboxed agent (the
	// commit agent in particular) authors commits as the user instead of the
	// base image's default identity. Env vars override git config for every git
	// invocation in the session — author and committer alike — so this requires
	// NO per-repo `.git/config` write and can't be bypassed by which git command
	// the agent happens to run. Empty (either one) leaves the sandbox default.
	GitName  string
	GitEmail string

	// SigningKey, when set, is the user's SSH signing public key (the
	// `user.signingkey` from their host git config, present only when they sign
	// commits with an SSH key). execArgs then injects the git config needed to
	// SSH-sign commits inside the sandbox — user.signingkey, gpg.format=ssh,
	// commit.gpgsign=true — and crucially forces gpg.ssh.program=ssh-keygen. The
	// host's configured signer is often a macOS/1Password binary (op-ssh-sign)
	// that does not exist in the Linux sandbox; ssh-keygen instead signs through
	// the SSH agent. Empty leaves commits unsigned.
	//
	// We do NOT forward the SSH agent ourselves. sbx already exposes a working
	// agent inside every sandbox at /run/ssh-agent.sock (its own forwarder,
	// which it sets as SSH_AUTH_SOCK) proxied to whatever agent the sandboxd
	// daemon was launched with. Bind-mounting the host's own agent socket does
	// not work — a macOS unix socket has no listener reachable across the Docker
	// VM boundary (connect: connection refused) — and overriding SSH_AUTH_SOCK
	// to that path would only clobber sbx's working socket. So signing relies on
	// sandboxd being started with the private workingman ssh-agent (started by
	// start.sh, key loaded from 1Password) as its SSH_AUTH_SOCK, and the wrapper leaves SSH_AUTH_SOCK alone.
	//
	// IMPORTANT: SigningKey being non-empty means signing is *configured*, not
	// that it will *work* — signingPreflight verifies the forwarded agent
	// actually holds a key once the sandbox exists, and Run() clears this field
	// (via withSigningPreflightResult) when it doesn't, so execArgs never sees a
	// SigningKey it can't honor. Read SigningKey after that point (e.g. in
	// execArgs) as "signing is configured AND was proven reachable this run".
	SigningKey string

	// signingPreflightFailed is set internally by Run() when signingPreflight
	// determines the forwarded SSH agent has no key (see
	// withSigningPreflightResult). It is not part of the wrapper's external
	// configuration surface — main.go never sets it — but is surfaced into
	// session.json via sessionRecord so the degradation is visible in session
	// state, not just a stderr line that's easy to miss when the daemon runs
	// headless.
	signingPreflightFailed bool

	// useGateway is set internally by Run() when `sbx secret ls` shows a
	// custom secret targeting gatewayHost (global, or scoped to this sandbox).
	// sbx's proxy only swaps the placeholder token for the real credential on
	// requests to that host, so pointing ANTHROPIC_BASE_URL at the gateway
	// without the secret would just fail auth; execArgs adds it only when set.
	useGateway bool

	// pushPreflightFailed is set internally when the commit agent's ssh push
	// preflight fails (see pushPreflightError); recorded in session.json.
	pushPreflightFailed bool

	// mcpURL is set internally by Run() to the sandbox-reachable URL of this
	// sandbox's MCP gateway (see ensureMCPGateway); execArgs injects it as
	// MCP_URL. Empty when the gateway is disabled or could not be minted.
	mcpURL string

	// sbxSleep, when set, replaces the backoff sleep between retries of the
	// JSON-parsed sbx calls (`sbx ls`, `sbx secret ls`; see sbxClient); a test
	// seam.
	sbxSleep func(context.Context, time.Duration) error

	// extraCA is ExtraCACerts as loaded and validated by Run; zero when
	// ExtraCACerts is empty.
	extraCA sbx.ExtraCA

	// LifecycleID and LifecycleStart continue the daemon's lifecycle trace of
	// this sandbox's creation (internal/lifecycle): the correlation id and
	// when the daemon picked the request up. LifecycleLog is the file (the
	// daemon's daemon.log) the `sandbox lifecycle:` lines are appended to.
	// Without an id Run starts a trace of its own; without a log the lines
	// go to stderr.
	LifecycleID    string
	LifecycleStart time.Time
	LifecycleLog   string

	// lifecycleNow and lifecycleLogf replace the trace's clock and line
	// writer; test seams.
	lifecycleNow  func() time.Time
	lifecycleLogf func(format string, args ...any)

	// sbxOutput, set by Run to sbx.ExecOutput, runs the JSON-parsed sbx calls
	// with stdout and stderr kept apart. When nil (tests driving ensureSandbox
	// directly), listSandboxes adapts the commandFunc it was given instead.
	sbxOutput sbx.OutputFunc
}

// sbxClient is the sbx.Client every JSON-parsed sbx call goes through: stdout
// decoded on its own, retried with backoff, logged per session, and
// serialized across every acp-wrapper (and the daemon) on the host by
// sbx.LockPath beside the sessions root, held only while sbx runs.
func (c Config) sbxClient(run sbx.OutputFunc) sbx.Client {
	q := sbx.Client{
		Run:     run,
		SbxPath: c.SbxPath,
		Sleep:   c.sbxSleep,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: %s\n", c.SessionID, fmt.Sprintf(format, args...))
		},
	}
	if c.SessionsRoot != "" {
		q.LockPath = sbx.LockPath(c.SessionsRoot)
	}
	return q
}

// SessionDir is the per-session directory holding the socket and session.json.
func (c Config) SessionDir() string {
	return filepath.Join(c.SessionsRoot, c.SessionID)
}

// SocketPath is the unix socket the TUI connects to for this session.
func (c Config) SocketPath() string {
	return filepath.Join(c.SessionDir(), SocketName)
}

// LogPath is the raw ACP stream log for this session — see LogName.
func (c Config) LogPath() string {
	return filepath.Join(c.SessionDir(), LogName)
}

// sessionRecord projects the wrapper's config into the session.json the TUI
// reads to reconnect. createdAt is preserved across status updates so the
// "running" record keeps the "starting" record's birth time; updatedAt stamps
// each write. Must be called after normalize() so the derived sandbox name and
// absolute paths are populated.
func (c Config) sessionRecord(status session.Status, createdAt, updatedAt time.Time) session.Session {
	return session.Session{
		ID:            c.SessionID,
		SandboxName:   c.SandboxName,
		Status:        status,
		CreatedAt:     createdAt,
		UpdatedAt:     updatedAt,
		SocketPath:    c.SocketPath(),
		Workspaces:    c.Workspaces,
		Kit:           c.KitPath,
		LogPath:       c.LogPath(),
		ProjectPath:   c.ProjectPath,
		TaskPath:      c.TaskPath,
		Kind:          c.Kind,
		Persistent:    c.Persistent,
		SigningBroken: c.signingPreflightFailed,
		PushBroken:    c.pushPreflightFailed,
	}
}

// failRecord writes session.json as StatusFailed carrying err's message, for a
// session that gave up before its agent ever ran. Without it the record would
// be removed (or left at StatusStarting) and a watching TUI could not tell a
// session that failed to start from one still starting.
func failRecord(store session.Store, c Config, createdAt time.Time, err error) {
	rec := c.sessionRecord(session.StatusFailed, createdAt, time.Now())
	rec.Error = err.Error()
	_ = store.Write(rec)
}

// primaryWorkspace is the first mount — the ACP client's cwd inside the
// sandbox. Empty when no workspaces are configured.
func (c Config) primaryWorkspace() string {
	if len(c.Workspaces) > 0 {
		path, _ := SplitMount(c.Workspaces[0])
		return path
	}
	return ""
}

// ReadOnlySuffix marks a workspace as a read-only bind mount: `<path>:ro`, the
// spelling `sbx create` takes for extra workspaces. It is passed through to sbx
// unchanged; everywhere the wrapper needs the host path itself (cwd, the module
// cache probe, comparing against `sbx ls`) it goes through SplitMount.
const ReadOnlySuffix = ":ro"

// SplitMount separates a workspace argument into its host path and whether it
// is a read-only mount.
func SplitMount(w string) (path string, readOnly bool) {
	if p, ok := strings.CutSuffix(w, ReadOnlySuffix); ok {
		return p, true
	}
	return w, false
}

// JoinMount is the inverse of SplitMount.
func JoinMount(path string, readOnly bool) string {
	if readOnly {
		return path + ReadOnlySuffix
	}
	return path
}

// goModCacheName is the directory name of a staged offline Go module cache.
const goModCacheName = ".gomodcache"

// goModCacheDir returns the path to a pre-populated, writable Go module cache
// staged for this session, or "" if none exists. The task sandbox has no
// network credentials, so it cannot `go mod download` private
// github.com/docker/* modules (or the matching Go toolchain). As a workaround
// the orchestrator may stage an offline module cache — populated on the host,
// which DOES have the credentials — as a `.gomodcache` directory at the root of
// one of the session's workspaces. That workspace is bind-mounted read-write at
// its real host path, so the same path resolves inside the sandbox.
//
// Detection is by presence: the first workspace that either IS a directory
// named `.gomodcache` or carries one at its root wins. The first form is how a
// task agent sees it: its cwd is its own task worktree, which has no cache, so
// the daemon mounts `<shared>/.gomodcache` itself as an extra workspace
// (docs/explanation/parallel-task-worktrees.md W5). Stage it at the root of the code worktree (which is NOT
// itself a git repo — the repos are subdirectories, so `.gomodcache` sits
// outside them and can't be committed) rather than the orch control workspace,
// because the daemon recursively watches the orch tree and the cache's tens of
// thousands of subdirectories would otherwise exhaust its filesystem watches.
//
// When the cache exists, execArgs points the agent's `go` at it offline
// (GOMODCACHE + GOPROXY=off); when it does not, this returns "" and the sandbox
// resolves modules over the network exactly as before — so the behavior is
// opt-in per project and harmless to projects without a staged cache.
func (c Config) goModCacheDir() string {
	for _, w := range c.Workspaces {
		ws, ro := SplitMount(w)
		if ro {
			continue // a read-only mount can't serve as a writable module cache
		}
		if filepath.Base(filepath.Clean(ws)) == goModCacheName {
			if info, err := os.Stat(ws); err == nil && info.IsDir() {
				return filepath.Clean(ws)
			}
			continue
		}
		cache := filepath.Join(ws, goModCacheName)
		if info, err := os.Stat(cache); err == nil && info.IsDir() {
			return cache
		}
	}
	return ""
}

// gatewayHost is the LLM gateway the sandboxed Claude Code agent is pointed at
// when sbx holds a secret for it (see gatewaySecretConfigured).
const gatewayHost = sbx.LLMGatewayHost

// claudeEnv is injected into every `sbx exec` (see sbx.ClaudeEnv).
// ANTHROPIC_BASE_URL is added separately, and only when c.useGateway is set.
var claudeEnv = sbx.ClaudeEnv

// execArgs builds the argv (after the sbx binary) that runs acp-kit's
// claude-acp-client entrypoint inside the sandbox over `sbx exec`, producing an
// ACP client on the child's stdio.
//
// Unlike the daemon's interactive terminal-tab launches, this is NOT `-it`: ACP is
// newline-delimited JSON-RPC on raw stdio, so a pty would corrupt the protocol
// stream. `-w` pins the working directory to the primary workspace so the
// agent's cwd matches the mounted host path.
func (c Config) execArgs() []string {
	args := []string{"exec"}
	if c.mcpURL != "" {
		args = append(args, "-e", mcpgateway.EnvVar+"="+c.mcpURL)
	}
	if c.useGateway {
		args = append(args, "-e", "ANTHROPIC_BASE_URL=https://"+gatewayHost)
	}
	for _, kv := range claudeEnv {
		args = append(args, "-e", kv)
	}
	if m := strings.TrimSpace(c.Model); m != "" {
		args = append(args, "-e", "ANTHROPIC_MODEL="+m)
	}
	// Commit as the host user without a local .git/config: passing the identity
	// as environment overrides any git config (including the base image's baked
	// `agent@orch.local`) for every git command in the session — author AND
	// committer. gitsign.IdentityEnvArgs sets all four so a commit is fully
	// attributed (git falls back to its own config only when these are absent)
	// and returns nothing unless both name and email are present.
	args = append(args, gitsign.IdentityEnvArgs(c.GitName, c.GitEmail)...)
	// Point `go` at a host-staged offline module cache when one exists, so the
	// network-less sandbox can build/test code that depends on private
	// github.com/docker/* modules. The cache is pre-populated on the host (which
	// has the credentials) with every module AND the matching Go toolchain.
	// GOPROXY=off forces strictly offline resolution from the (writable) mounted
	// cache: pinned modules verify against the repo's go.sum and the toolchain
	// against its cached sumdb record — both already in the cache. (Deliberately
	// NOT setting GOSUMDB=off, which makes go refuse the not-in-go.sum toolchain
	// module, nor GOPRIVATE, which would force a direct git fetch the sandbox
	// can't authenticate.) Absent a staged cache this block is skipped and
	// module resolution is unchanged.
	if cache := c.goModCacheDir(); cache != "" {
		args = append(args,
			"-e", "GOMODCACHE="+cache,
			"-e", "GOFLAGS=-mod=mod",
			"-e", "GOPROXY=off",
		)
	}
	// Inject SSH commit-signing config when the host is set up for it (and the
	// preflight has proven the key reachable — see the SigningKey field doc,
	// which is cleared to "" otherwise). gitsign.SigningEnvArgs delivers it via
	// GIT_CONFIG_COUNT/KEY_n/VALUE_n and forces gpg.ssh.program=ssh-keygen so
	// signing runs against the SSH agent sbx exposes inside the sandbox
	// (SSH_AUTH_SOCK=/run/ssh-agent.sock, which we deliberately leave untouched).
	args = append(args, gitsign.SigningEnvArgs(c.SigningKey)...)
	if cwd := c.primaryWorkspace(); cwd != "" {
		args = append(args, "-w", cwd)
	}
	args = append(args, c.SandboxName, "--", "claude-acp-client")
	return args
}

// normalize fills defaults and validates required fields. It mutates the
// receiver so the resolved values (abs paths, derived sandbox name) are visible
// to callers via the path helpers.
func (c *Config) normalize() error {
	c.SessionID = strings.TrimSpace(c.SessionID)
	if c.SessionID == "" {
		return errors.New("acpwrapper: session id is required")
	}
	if c.SessionID == "." || c.SessionID == ".." || strings.ContainsAny(c.SessionID, `/\`) {
		return fmt.Errorf("acpwrapper: invalid session id %q: must be a single path segment", c.SessionID)
	}

	if c.Persistent && c.ExitWhenEmpty {
		return errors.New("acpwrapper: persistent and exit-when-empty are mutually exclusive (a session is either conversational or one-shot)")
	}
	if c.UnblockGrace < 0 || c.IdleTimeout < 0 {
		return errors.New("acpwrapper: unblock grace and idle timeout must not be negative")
	}
	if (c.UnblockGrace > 0 || c.IdleTimeout > 0) && !c.Persistent {
		return errors.New("acpwrapper: unblock grace / idle timeout only apply to a persistent session")
	}
	if c.UnblockGrace > 0 && strings.TrimSpace(c.ProjectPath) == "" {
		return errors.New("acpwrapper: unblock grace needs the project path to watch")
	}

	if strings.TrimSpace(c.KitPath) == "" && strings.TrimSpace(c.TemplateImage) == "" {
		return errors.New("acpwrapper: a template image (the prebuilt ACP sandbox image) or a kit path is required")
	}
	// A relative local kit dir would be resolved by sbx against whatever the
	// wrapper's cwd happens to be; pin it to an absolute path.
	c.KitPath = AbsKit(c.KitPath)

	if len(c.Workspaces) == 0 {
		return errors.New("acpwrapper: at least one workspace is required")
	}
	for i, w := range c.Workspaces {
		path, ro := SplitMount(w)
		abs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("acpwrapper: workspace %q: %w", w, err)
		}
		if ro && i == 0 {
			return fmt.Errorf("acpwrapper: workspace %q: the primary (first) workspace is the agent's cwd and must be writable", w)
		}
		c.Workspaces[i] = JoinMount(abs, ro)
	}

	if c.SessionsRoot == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("acpwrapper: resolve home dir for default sessions root: %w", err)
		}
		c.SessionsRoot = filepath.Join(home, ".workingman", "sessions")
	}
	abs, err := filepath.Abs(c.SessionsRoot)
	if err != nil {
		return fmt.Errorf("acpwrapper: sessions root %q: %w", c.SessionsRoot, err)
	}
	c.SessionsRoot = abs

	if c.SandboxName == "" {
		c.SandboxName = sandboxNamePrefix + c.SessionID
	}
	// Last stop before the name reaches `sbx create`: rewrite underscores (sbx
	// rejects them) and shorten anything past sbx.MaxNameLen to a deterministic
	// hashed form. The daemon already hands us a fitted name (see
	// runner.SandboxNameFor), but this is the choke point every invocation
	// passes through — including a hand-run acp-wrapper and the
	// "acp-<session-id>" default above, neither of which goes near the runner —
	// so the guarantee lives here too. Without it an over-long name fails
	// `sbx create` on every relaunch and the session can never start.
	c.SandboxName = sbx.SanitizeName(c.SandboxName)

	if c.SbxPath == "" {
		c.SbxPath = "sbx"
	}

	if ca := strings.TrimSpace(c.ExtraCACerts); ca != "" {
		abs, err := filepath.Abs(ca)
		if err != nil {
			return fmt.Errorf("acpwrapper: extra CA certs %q: %w", ca, err)
		}
		c.ExtraCACerts = abs
	} else {
		c.ExtraCACerts = ""
	}

	// Default the gateway record store even when no gateway is configured now,
	// so gateways recorded by an earlier, gateway-enabled run are still
	// released when their sandboxes go.
	if c.MCPGateway.Store.Dir == "" {
		c.MCPGateway.Store.Dir = mcpgateway.StateDir(c.SessionsRoot)
	}

	return nil
}

// loadExtraCA loads and validates c.ExtraCACerts into c.extraCA, logging its
// warnings (expired or non-CA certs) to w. It is a no-op when ExtraCACerts is
// empty.
func (c *Config) loadExtraCA(w io.Writer) error {
	c.extraCA = sbx.ExtraCA{}
	if c.ExtraCACerts == "" {
		return nil
	}
	ca, err := sbx.LoadExtraCA(c.ExtraCACerts)
	if err != nil {
		return fmt.Errorf("acpwrapper: %w", err)
	}
	for _, warn := range ca.Warnings {
		fmt.Fprintf(w, "acp-wrapper: session %s: warning: %s\n", c.SessionID, warn)
	}
	fmt.Fprintf(w, "acp-wrapper: session %s: extra CA certs %s: %d certificate(s): %s\n",
		c.SessionID, ca.Path, len(ca.Certs), strings.Join(ca.Subjects(), "; "))
	c.extraCA = ca
	return nil
}

// commandFunc runs an external command and returns its combined output. It is
// the single seam through which sandbox management shells out to sbx; tests
// replace it to assert argv and simulate sbx responses without a sandbox host.
type commandFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// createSandbox runs `sbx create claude --name <name> [--kit <kit>]
// [-t <image>] <c.Workspaces...>` and then applies c.Policies in declaration order (so
// deny-all + allow-host stacks evaluate left-to-right), followed by the MCP
// gateway's allow rules, then installs the extra CA (ensureExtraCA) when one
// is configured. The sandbox's gateway is POSTed before `sbx create`
// and recorded after those steps succeed (DELETEd if any step fails). No `--static-mcp` flags: MCP servers reach the
// sandbox through its per-sandbox gateway (MCP_URL) instead.
// It is the one place that "attaches" a sandbox's workspace mounts, used both
// for a brand-new sandbox and to repair one whose mounts must change (the
// caller is responsible for `sbx rm --force`-ing name first in that case).
func createSandbox(ctx context.Context, run commandFunc, c Config, name string) (string, error) {
	args := []string{"create", "claude", "--name", name}
	if c.KitPath != "" {
		args = append(args, "--kit", c.KitPath)
	}
	// A prebuilt template also needs a pull policy. sbx defaults to
	// `--pull always`, which reaches for a registry on every create — and the
	// sandbox runtime keeps its OWN image store, separate from the host
	// docker's, so an image built locally with `docker build` is NOT visible
	// here until it is loaded in (`docker save` | `sbx template load`). Without
	// this, `sbx create -t <locally-built>` fails at PREPARE IMAGE with a
	// registry 403 for an image sitting right there in `docker images`.
	// `missing` uses a loaded/cached image without touching the network, and
	// pulls a registry-hosted (public) image into the sandbox store only on
	// first use — so the per-create path stays offline once it's cached, but a
	// wiped store (e.g. after an sbx upgrade) self-heals instead of failing
	// every create with "not cached locally and pull_policy=never". The
	// flip side: a cached tag is never re-pulled, so a changed image must ship
	// under a new tag (acp-kit's IMAGE_VERSION) to reach new sandboxes. The
	// stock-template path keeps sbx's own default untouched.
	if img := strings.TrimSpace(c.TemplateImage); img != "" {
		args = append(args, "-t", img, "--pull", "missing")
	}
	gwRules, err := c.MCPGateway.PolicyRules()
	if err != nil {
		return "", fmt.Errorf("acpwrapper: mcp gateway policy %s: %w", name, err)
	}
	// Mint the gateway before the sandbox exists; it is recorded only once
	// the sandbox and its policies are in place (ensureMCPGateway then reuses
	// it), and DELETEd again if creating the sandbox fails.
	tr := lifecycle.From(ctx)
	span := tr.Begin("gateway_prepare")
	gw := c.MCPGateway.Prepare(ctx, name)
	span.End(nil)
	args = append(args, mcpgateway.CreateEnvArgs(gw)...)
	args = append(args, c.Workspaces...)
	fail := func(err error) (string, error) {
		span.End(err)
		c.MCPGateway.Discard(ctx, gw)
		return "", err
	}
	span = tr.Begin("sandbox_create")
	createStart := time.Now()
	out, err := run(ctx, c.SbxPath, args...)
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: sbx create %s took %s\n", c.SessionID, name, time.Since(createStart))
	if err != nil {
		return fail(fmt.Errorf("acpwrapper: sbx create %s: %w: %s", name, err, strings.TrimSpace(string(out))))
	}
	span.End(nil)
	span = tr.Begin("policy_apply")
	for _, r := range append(slices.Clone(c.Policies), gwRules...) {
		if err := r.Validate(); err != nil {
			return fail(fmt.Errorf("acpwrapper: sbx policy %s: %w", name, err))
		}
		if out, err := run(ctx, c.SbxPath, r.CLIArgs(name)...); err != nil {
			return fail(fmt.Errorf("acpwrapper: sbx policy %s %s %s %s: %w: %s",
				r.Action, r.Kind, name, r.Resource, err, strings.TrimSpace(string(out))))
		}
	}
	span.End(nil)
	span = tr.Begin("extra_ca_install")
	if err := ensureExtraCA(ctx, run, c, name); err != nil {
		return fail(err)
	}
	span.End(nil)
	span = tr.Begin("gateway_save")
	err = c.MCPGateway.Save(gw)
	span.End(err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING %v\n", c.SessionID, err)
		c.MCPGateway.Discard(ctx, gw)
	}
	c.saveHarness(name)
	return name, nil
}

// ensureSandbox makes a sandbox exist with exactly c.Workspaces mounted,
// built from c.TemplateImage (and c.KitPath when set), and returns c.SandboxName. It mirrors the
// daemon's idempotent SandboxCreator so the wrapper is safe to relaunch:
//
//  1. `sbx ls --json` to find an existing sandbox by c.SandboxName.
//  2. Same workspace set → reuse c.SandboxName. This is the existing
//     task<->commit-agent reuse fast path (same derived name). c.Policies
//     and then the MCP gateway's allow rules are re-applied best-effort, in
//     the create order, so rules added to the task since the sandbox was
//     created hold, and a sandbox created before the gateway was configured
//     can still reach it. The extra CA, when configured, is ensured (a
//     failure is a launch error), so a sandbox created before the setting
//     gets it too.
//  3. Different set → `sbx rm --force`, release its MCP gateway, then fall
//     through (self-heals drift).
//  4. No sandbox named c.SandboxName, or it was just removed by (3):
//     `sbx create claude --name <name> [--kit <kit>] [-t <image>] <ws...>`, then one
//     `sbx policy <action> <kind> --sandbox <name> <resource>` per rule in
//     c.Policies, in declaration order (so deny-all + allow-host stacks
//     evaluate left-to-right), then the gateway's allow rules, then the
//     extra CA install when configured.
//
// On create the gateway is minted first (createSandbox → Manager.Prepare),
// before `sbx create`, and recorded once the sandbox and its policies exist;
// ensureMCPGateway then reuses it. MCP_URL is injected per `sbx exec`, not
// baked in at create time, so an existing sandbox whose gateway is gone just
// gets a new one from ensureMCPGateway — it is never recreated for that.
//
// A cache miss always means "create a fresh sandbox under c.SandboxName" —
// this never looks up or adopts any other sandbox by a different name.
//
// On the stock template, the dominant cost of a cache miss's `sbx create` is
// the kit's install step (Node 22 + the ACP client's native binary, pulled
// over the network on every create) — see createSandbox's timing log and the
// starting->running gap logged in Run. TemplateImage moves that cost to image
// build time.
func ensureSandbox(ctx context.Context, run commandFunc, c Config) (string, error) {
	tr := lifecycle.From(ctx)
	span := tr.Begin("sandbox_list")
	sandboxes, err := listSandboxes(ctx, run, c)
	span.End(err)
	if err != nil {
		return "", fmt.Errorf("acpwrapper: %w", err)
	}
	if existing, ok := sandboxes[c.SandboxName]; ok {
		drift := ""
		if c.RequireOktaGateway {
			drift = c.harnessDrift(c.SandboxName)
		}
		if sameWorkspaceSet(existing, c.Workspaces) && drift == "" {
			_ = tr.Phase("policy_reapply", func() error { reapplyPolicies(ctx, run, c); return nil })
			// A reused sandbox may predate the extra CA setting (or have
			// lost the install): ensure it on every launch.
			if err := tr.Phase("extra_ca_install", func() error {
				return ensureExtraCA(ctx, run, c, c.SandboxName)
			}); err != nil {
				return "", err
			}
			return c.SandboxName, nil
		}
		if drift != "" {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: recreating sandbox %q: %s\n", c.SessionID, c.SandboxName, drift)
			warnScopedLLMSecret(ctx, run, c)
		}
		span := tr.Begin("sandbox_remove")
		if out, err := run(ctx, c.SbxPath, "rm", "--force", c.SandboxName); err != nil {
			err = fmt.Errorf("acpwrapper: sbx rm %s: %w: %s", c.SandboxName, err, strings.TrimSpace(string(out)))
			span.End(err)
			return "", err
		}
		c.MCPGateway.Release(ctx, c.SandboxName)
		c.removeHarness(c.SandboxName)
		span.End(nil)
	}

	return createSandbox(ctx, run, c, c.SandboxName)
}

// ensureExtraCA installs the extra CA bundle loaded by Run (c.extraCA) into
// the sandbox's system trust store (sbx.EnsureExtraCA), before any preflight
// or agent uses the network: node reads NODE_EXTRA_CA_CERTS (the system
// bundle) only at startup. Idempotent, so it runs on every launch, create or
// reuse. A no-op, with no sbx call, when no extra CA is configured.
func ensureExtraCA(ctx context.Context, run commandFunc, c Config, name string) error {
	msg, err := sbx.EnsureExtraCA(ctx, sbx.RunFunc(run), c.SbxPath, name, c.extraCA)
	if err != nil {
		return fmt.Errorf("acpwrapper: %w", err)
	}
	if msg != "" {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: sandbox %s: %s\n", c.SessionID, name, msg)
	}
	return nil
}

// reapplyPolicies applies c.Policies, then the MCP gateway's allow rules, to
// a reused sandbox, in the order createSandbox applies them. Best-effort: a
// failure (sbx refusing a duplicate rule, say) is logged, never returned —
// the sandbox already holds every rule it was created with, so this only adds
// rules the task (or the gateway) gained since.
func reapplyPolicies(ctx context.Context, run commandFunc, c Config) {
	rules := slices.Clone(c.Policies)
	gwRules, err := c.MCPGateway.PolicyRules()
	if err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING mcp gateway policy: %v\n", c.SessionID, err)
	}
	rules = append(rules, gwRules...)
	for _, r := range rules {
		if err := r.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING skipping policy on %s: %v\n", c.SessionID, c.SandboxName, err)
			continue
		}
		if out, err := run(ctx, c.SbxPath, r.CLIArgs(c.SandboxName)...); err != nil {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING sbx policy %s %s %s %s: %v: %s\n",
				c.SessionID, r.Action, r.Kind, c.SandboxName, r.Resource, err, strings.TrimSpace(string(out)))
		}
	}
}

// ensureMCPGateway makes sure the sandbox has a live per-sandbox MCP gateway
// and returns the sandbox-reachable URL to inject as MCP_URL: the recorded
// gateway when it is still valid, otherwise a freshly minted one (see
// mcpgateway.Manager.Ensure). The URL is also written into the sandbox's persistent env file
// (mcpgateway.PersistEnvArgs), best-effort, so shells a human opens in the
// sandbox see it too. Any failure is logged and yields "": the agent then
// runs without the gateway rather than not at all.
func ensureMCPGateway(ctx context.Context, run commandFunc, c Config) string {
	if !c.MCPGateway.Enabled() {
		return ""
	}
	rec, err := c.MCPGateway.Ensure(ctx, c.SandboxName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING no MCP gateway for sandbox %q: %v\n", c.SessionID, c.SandboxName, err)
		return ""
	}
	if out, err := run(ctx, c.SbxPath, mcpgateway.PersistEnvArgs(c.SandboxName, rec.SandboxURL)...); err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING could not record %s in %s: %v: %s\n",
			c.SessionID, mcpgateway.EnvVar, mcpgateway.EnvFile, err, strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: MCP gateway %s (%s) at %s\n",
		c.SessionID, rec.ID, strings.Join(rec.Servers, ","), rec.SandboxURL)
	return rec.SandboxURL
}

// sweepMCPGateways releases the recorded gateways of sandboxes that no
// longer exist — kept sandboxes someone removed by hand, or ones whose
// wrapper died before its exit cleanup. Best-effort and quiet on success.
func sweepMCPGateways(ctx context.Context, run commandFunc, c Config) {
	if recs, err := c.MCPGateway.Store.List(); err != nil || len(recs) == 0 {
		return
	}
	sandboxes, err := listSandboxes(ctx, run, c)
	if err != nil {
		return // can't tell what's gone; never release on a guess
	}
	c.MCPGateway.Sweep(ctx, func(name string) bool {
		_, ok := sandboxes[name]
		return ok || name == c.SandboxName
	}, mcpgateway.SweepGrace)
}

// listSandboxes returns every sandbox's workspace list, keyed by name, from
// `sbx ls --json` — the stable read interface sbx exposes. Used to find an
// existing sandbox by c.SandboxName. It goes through c.sbxClient: stdout only
// (c.sbxOutput; run's combined output when unset), WARN and JSON log lines
// around the list skipped, retried up to 5 times under the host-wide lock.
func listSandboxes(ctx context.Context, run commandFunc, c Config) (map[string][]string, error) {
	out := c.sbxOutput
	if out == nil {
		out = sbx.Combined(sbx.RunFunc(run))
	}
	list, err := c.sbxClient(out).List(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string][]string, len(list))
	for _, s := range list {
		m[s.Name] = s.Workspaces
	}
	return m, nil
}

// gatewaySecretConfigured reports whether sbx holds an LLM gateway secret for
// c.SandboxName (see sbx.Client.GatewayConfigured). run's stdout alone is
// decoded, stderr only quoted in errors. `sbx secret ls` goes through
// c.sbxClient like `sbx ls`: retried with backoff and serialized across every
// acp-wrapper on the host by the lock beside the sessions root, held only
// while sbx runs — many sessions starting at once otherwise trip sbx's own
// docker hub refresh lock and get a WARN instead of the secrets. An error
// means every attempt failed.
func gatewaySecretConfigured(ctx context.Context, run sbx.OutputFunc, c Config) (bool, error) {
	return c.sbxClient(run).GatewayConfigured(ctx, c.SandboxName)
}

// sameWorkspaceSet reports whether a and b contain the same paths, ignoring
// order (sbx exposes no ordering semantics for mounts).
func sameWorkspaceSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	// Compare host paths only: whether `sbx ls` reports a read-only mount with
	// its `:ro` suffix is not something we rely on either way.
	seen := make(map[string]bool, len(a))
	for _, x := range a {
		p, _ := SplitMount(x)
		seen[p] = true
	}
	for _, x := range b {
		p, _ := SplitMount(x)
		if !seen[p] {
			return false
		}
	}
	return true
}

// keepForTaskStatus reports whether a sandbox should be preserved given the
// task's final status. A failed or blocked task keeps its sandbox so a human or
// the wolf agent can inspect what went wrong; a task still marked "running" kept
// its sandbox too, because that means the agent exited without writing a
// terminal status (it crashed mid-task), which is exactly when the post-mortem
// state matters. A clean success/committed run — or a task never started
// (ready) — is torn down.
func keepForTaskStatus(s task.Status) bool {
	switch s {
	case task.StatusFailed, task.StatusBlocked, task.StatusRunning:
		return true
	default:
		return false
	}
}

// removeSandboxOnExit disposes of the session's sbx sandbox after its agent
// has exited, so per-task sandboxes don't accumulate across a project's run.
// "Disposes of" means `sbx rm --force`-ing it — best-effort: a failure is
// logged, never returned, because the session has already ended cleanly and
// a lingering sandbox is a resource leak, not a correctness bug.
//
// The sandbox is KEPT (not removed) when any of the following hold:
//   - shuttingDown: we're exiting on a signal rather than the agent finishing on
//     its own. A restart should find its sandboxes intact so it can resume, so a
//     signal-driven teardown must not delete them.
//   - c.SaveSandbox: the task carried save_sandbox: true — an explicit request
//     to preserve in-sandbox state.
//   - the task's final status warrants it (keepForTaskStatus). This is what
//     actually retains a failed run's sandbox: the daemon only learns the run
//     failed after this wrapper has exited, so it can't set save_sandbox in
//     time — reading the status here is the wrapper's own decision.
//
// Otherwise every sandbox is unconditionally `sbx rm --force`-d: there is no
// pool or cross-session reuse, so every clean exit tears its sandbox down.
//
// A fresh ctx is required from the caller: the wrapper's run context is already
// cancelled by the agent's exit, and reusing it would kill `sbx rm` before it ran.
func removeSandboxOnExit(ctx context.Context, run commandFunc, c Config, shuttingDown bool) {
	if shuttingDown {
		return
	}
	if c.SaveSandbox {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: keeping sandbox %q (save_sandbox set)\n",
			c.SessionID, c.SandboxName)
		return
	}
	if c.TaskPath != "" {
		t, err := task.Load(c.TaskPath)
		if err != nil {
			// Can't tell how the task ended; preserve the sandbox and say why —
			// an unreadable task file is itself worth investigating.
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: keeping sandbox %q (task file %s unreadable: %v)\n",
				c.SessionID, c.SandboxName, c.TaskPath, err)
			return
		}
		if t.SaveSandbox || keepForTaskStatus(t.Status) {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: keeping sandbox %q (task status %q, save_sandbox=%v)\n",
				c.SessionID, c.SandboxName, t.Status, t.SaveSandbox)
			return
		}
	}
	if out, err := run(ctx, c.SbxPath, "rm", "--force", c.SandboxName); err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: sbx rm --force %q failed: %v: %s\n",
			c.SessionID, c.SandboxName, err, strings.TrimSpace(string(out)))
		return
	}
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: removed sandbox %q\n", c.SessionID, c.SandboxName)
	c.removeHarness(c.SandboxName)
	// The sandbox is gone, so is the only user of its MCP gateway. A kept
	// sandbox keeps its gateway: a relaunch reuses both.
	c.MCPGateway.Release(ctx, c.SandboxName)
}

// signingPreflight verifies, once the sandbox exists, that the SSH agent sbx
// forwards into it actually holds a key — the runtime precondition ssh-keygen
// needs to sign. Config resolution (main's readGitSigningConfig) proves signing
// is *configured*; this proves the key is *reachable*, which is a separate,
// runtime-varying fact: the private ssh-agent can be empty, or sandboxd can have been
// restarted since orch launched and lost the private workingman ssh-agent. Without this the
// gap only surfaces at commit time as a signing failure.
//
// Returns checked=false when signing isn't configured (nothing to verify), and
// otherwise ok=true iff the forwarded agent lists at least one identity.
// `ssh-add -l` exits non-zero (so run returns an error) when the agent has no
// identities or is unreachable, so a good result is a nil error whose output
// carries a key fingerprint.
func signingPreflight(ctx context.Context, run commandFunc, c Config) (checked, ok bool) {
	return gitsign.Preflight(ctx, gitsign.RunFunc(run), c.SbxPath, c.SandboxName, c.SigningKey)
}

// pushPreflightError verifies the forwarded agent can authenticate a git push.
// It only applies to sessions that push (c.Push — the commit agent on a push
// task, and the archive agent publishing a finished work stream at cleanup);
// every other session returns nil without running anything. A non-nil error
// carries an actionable message and makes Run abort instead of failing
// silently at `git push`.
func pushPreflightError(ctx context.Context, run commandFunc, c Config) error {
	if !c.Push {
		return nil
	}
	res := gitsign.PushPreflight(ctx, gitsign.RunFunc(run), c.SbxPath, c.SandboxName)
	if res.OK {
		return nil
	}
	return fmt.Errorf("acpwrapper: push preflight FAILED for sandbox %q: %s", c.SandboxName, res.Reason)
}

// withSigningPreflightResult is the actual fix for the root cause this task
// tracks down: execArgs previously forced commit.gpgsign=true whenever
// c.SigningKey was set, with no guard on signingPreflight's result. When the
// forwarded agent turned out to have no key (private agent empty, or sandboxd
// restarted since orch launched and lost the private agent — see
// signingPreflight), every `git commit` inside the sandbox hard-failed trying
// to sign against an empty agent. That is the actual mechanism behind "the
// commit agent is not working": not merely "commits land unsigned" but "the
// commit agent cannot commit at all", since Run() previously only logged a
// WARNING and launched the ACP client anyway with signing still forced on.
//
// Clearing SigningKey here — the single field execArgs gates the whole signing
// block on — makes a failed preflight degrade to unsigned commits (still
// useful; the commit lands) instead of a hard failure, while leaving the
// checked=true, ok=false case loud: Run() logs it prominently and records it
// in session.json (see sessionRecord's SigningBroken) before this call clears
// the field, so both the stderr log and the durable session state say signing
// was disabled and why. checked=false (signing not configured) or ok=true
// (preflight passed) leave c unchanged.
func withSigningPreflightResult(c Config, checked, ok bool) Config {
	if checked && !ok {
		c.SigningKey = ""
		c.signingPreflightFailed = true
	}
	return c
}

// Run is the wrapper's blocking main loop. It normalizes the config, ensures
// the sandbox, starts the sandboxed ACP client over `sbx exec`, listens on the
// session's agent.sock, and bridges each TUI connection to the ACP client's
// stdio. It returns when ctx is cancelled or the ACP client exits, removing the
// socket on the way out.
func Run(ctx context.Context, c Config) (err error) {
	if err := c.normalize(); err != nil {
		return err
	}

	if err := os.MkdirAll(c.SessionDir(), 0o755); err != nil {
		return fmt.Errorf("acpwrapper: create session dir %s: %w", c.SessionDir(), err)
	}

	// Record the session as soon as the directory exists so a TUI that lists
	// the sessions root mid-startup sees it (as "starting") rather than a bare,
	// metadata-less directory. The store roots at the same SessionsRoot the path
	// helpers use, so it writes session.json next to agent.sock.
	store := session.Store{Root: c.SessionsRoot}
	createdAt := time.Now()

	// Time each step of bringing the sandbox up (internal/lifecycle),
	// continuing the daemon's trace when it handed one over. The trace ends
	// once the agent is ready, or with the error that stopped it.
	tr, closeTrace := c.lifecycleTrace()
	defer closeTrace()
	defer func() { tr.End(err) }()
	ctx = lifecycle.With(ctx, tr)
	run := commandFunc(tr.Run(execCommand))
	if err := store.Write(c.sessionRecord(session.StatusStarting, createdAt, createdAt)); err != nil {
		return err
	}

	// Re-validate the extra CA bundle on every launch: orch checked it at
	// startup, but the file may have been refreshed or removed since.
	if err := tr.Phase("extra_ca_load", func() error { return c.loadExtraCA(os.Stderr) }); err != nil {
		failRecord(store, c, createdAt, err)
		return err
	}

	// A configured MCP gateway that is not answering yet (standalone-codemode
	// listens only after attaching its whole catalog) must not leave the agent
	// without MCP_URL for its whole life: wait for it, and fail the launch if
	// it never comes up, so the daemon retries (and eventually blocks with
	// this reason) instead of running an agent that cannot reach its MCPs.
	if c.RequireOktaGateway && !c.MCPGateway.Enabled() {
		err := errors.New("acpwrapper: okta-gateway required but no MCP gateway is configured (--mcp-gateway-url and --mcp-server/--mcp-dynamic); the agent would get the stock mcp-gateway server instead")
		failRecord(store, c, createdAt, err)
		return err
	}
	if err := tr.Phase("gateway_wait", func() error {
		return c.MCPGateway.WaitReady(ctx, c.SandboxName, c.MCPGatewayReadyTimeout)
	}); err != nil {
		err = fmt.Errorf("acpwrapper: MCP gateway (okta-gateway) unavailable, not starting the agent without it: %w", err)
		failRecord(store, c, createdAt, err)
		return err
	}

	c.sbxOutput = tr.Output(sbx.ExecOutput)
	ensureStart := time.Now()
	span := tr.Begin("sandbox_ensure")
	sandboxName, err := ensureSandbox(ctx, run, c)
	span.End(err)
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ensureSandbox took %s\n", c.SessionID, time.Since(ensureStart))
	if err != nil {
		failRecord(store, c, createdAt, err)
		return err
	}
	c.SandboxName = sandboxName

	// Record on the task what it is actually running under: the harness (the
	// sbx template the sandbox was created from) now, the concrete model once
	// the agent reports it (observed on the stdout fan-out below).
	rec := newRunRecorder(c)
	rec.setHarness(c.Harness())

	// Per-sandbox MCP gateway → MCP_URL (see ensureMCPGateway), then release
	// the gateways of sandboxes that have since disappeared.
	span = tr.Begin("gateway_ensure")
	c.mcpURL = ensureMCPGateway(ctx, run, c)
	span.End(nil)
	_ = tr.Phase("gateway_sweep", func() error { sweepMCPGateways(ctx, run, c); return nil })
	if c.RequireOktaGateway {
		if err := tr.Phase("okta_preflight", func() error { return requireOktaGateway(ctx, run, c) }); err != nil {
			failRecord(store, c, createdAt, err)
			return err
		}
	}

	// Route the agent through the LLM gateway only when sbx can authenticate
	// it there; otherwise leave ANTHROPIC_BASE_URL unset (the default API).
	// Not knowing is a failure, not "no secret": falling back to the default
	// API on a TLS-inspecting network only fails later, less clearly.
	span = tr.Begin("llm_secret_check")
	useGateway, err := gatewaySecretConfigured(ctx, c.sbxOutput, c)
	span.End(err)
	if err != nil {
		err = fmt.Errorf("acpwrapper: cannot tell whether sbx holds the %s secret, not starting the agent without knowing whether to set ANTHROPIC_BASE_URL: %w", gatewayHost, err)
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
		failRecord(store, c, createdAt, err)
		return err
	}
	c.useGateway = useGateway
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: LLM gateway %s: %v\n", c.SessionID, gatewayHost, useGateway)
	if err := tr.Phase("llm_tls_preflight", func() error { return llmTLSPreflight(ctx, run, c) }); err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
		failRecord(store, c, createdAt, err)
		return err
	}
	if err := tr.Phase("git_tls_preflight", func() error { return gitTLSPreflight(ctx, run, c) }); err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
		failRecord(store, c, createdAt, err)
		return err
	}

	// Signing preflight: when signing is configured, confirm the forwarded agent
	// can actually reach a key. This runs fresh on every Run() invocation — every
	// retry of a task spawns a new acp-wrapper process, hence a new Run() call —
	// regardless of whether ensureSandbox just created the sandbox or reused an
	// existing one: the forwarded agent at /run/ssh-agent.sock is a host-level
	// property proxied live by sandboxd, not something baked into a sandbox at
	// creation time. So a task retried against a reused sandbox (see
	// keepForTaskStatus) still gets a live, current read of agent health, and if
	// the underlying sandboxd/ssh-agent issue was fixed between attempts, this
	// preflight (and therefore signing) recovers on the very next retry without
	// ensureSandbox needing to know or care about signing health itself.
	//
	// A failed preflight no longer just warns: withSigningPreflightResult clears
	// c.SigningKey so execArgs stops forcing commit.gpgsign=true, and every
	// `git commit` in this session succeeds unsigned instead of hard-failing
	// against an agent with no key (see withSigningPreflightResult's doc for why
	// that was the actual "commit agent is not working" mechanism). The failure
	// is still loud: logged prominently here, and recorded durably in
	// session.json via sessionRecord's SigningBroken so it's visible to a
	// reconnecting TUI/daemon, not only to whoever happens to be tailing stderr.
	span = tr.Begin("signing_preflight")
	checked, ok := signingPreflight(ctx, run, c)
	if checked && !ok {
		span.End(errors.New("forwarded SSH agent holds no key; signing off"))
	}
	span.End(nil)
	if checked && !ok {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING signing preflight FAILED — the SSH "+
			"agent forwarded into sandbox %q has no key. Commit signing is DISABLED for this session "+
			"so `git commit` still succeeds (UNSIGNED) instead of hard-failing. Likely sandboxd was restarted without "+
			"the private ssh-agent started by start.sh; run ./check-signing.sh to fix.\n",
			c.SessionID, c.SandboxName)
	} else if checked {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: signing preflight OK — forwarded agent holds a key\n", c.SessionID)
	}
	c = withSigningPreflightResult(c, checked, ok)

	// Push preflight: the commit agent's last step is `git push` over ssh, which
	// depends on the same forwarded agent but is NOT covered by the signing
	// check (it only runs when signing is configured, and only proves a key
	// exists). Fail loudly and early with an actionable message rather than
	// letting the agent do its work and block at push time.
	if err := tr.Phase("push_preflight", func() error { return pushPreflightError(ctx, run, c) }); err != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
		c.pushPreflightFailed = true
		failRecord(store, c, createdAt, err)
		return err
	}

	// Cancelling this child context tears down the ACP client process when the
	// listener stops (and vice versa), so neither outlives the other. Keep a
	// handle on the parent so the exit path can tell an external signal
	// (parent cancelled) from the agent finishing on its own (only the child
	// cancelled) — the two want opposite sandbox-cleanup behavior.
	parentCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Start the sandboxed ACP client. Its stdin/stdout carry newline-delimited
	// ACP JSON-RPC, which the socket bridges to/from the TUI; its stderr is the
	// bridge's own diagnostics (the entrypoint keeps logging off stdout).
	proc := exec.CommandContext(ctx, c.SbxPath, c.execArgs()...)
	proc.Stderr = os.Stderr
	procStdin, err := proc.StdinPipe()
	if err != nil {
		return fmt.Errorf("acpwrapper: acp client stdin pipe: %w", err)
	}
	procStdout, err := proc.StdoutPipe()
	if err != nil {
		return fmt.Errorf("acpwrapper: acp client stdout pipe: %w", err)
	}
	span = tr.Begin("acp_client_start")
	started := time.Now()
	if c.lifecycleNow != nil {
		started = c.lifecycleNow()
	}
	err = proc.Start()
	tr.Command(c.SbxPath, c.execArgs(), started, err)
	span.End(err)
	if err != nil {
		return fmt.Errorf("acpwrapper: start acp client (%s %s): %w", c.SbxPath, strings.Join(c.execArgs(), " "), err)
	}

	// Bind agent.sock. Remove a stale socket from a prior run first — bind
	// fails if the path already exists.
	span = tr.Begin("socket_listen")
	if err := os.Remove(c.SocketPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		span.End(err)
		return fmt.Errorf("acpwrapper: remove stale socket %s: %w", c.SocketPath(), err)
	}
	ln, err := net.Listen("unix", c.SocketPath())
	span.End(err)
	if err != nil {
		return fmt.Errorf("acpwrapper: listen on %s: %w", c.SocketPath(), err)
	}

	// Open the stream log the bridge tees the agent's ACP output into, so a TUI
	// that reconnects after a restart can replay this session's prior output.
	// O_APPEND keeps a relaunch's output continuous rather than truncating. A
	// failure here is non-fatal: without the log, reconnect just loses replayable
	// scrollback (the live stream still works), so we log and press on. The nil
	// interface (not a nil *os.File) is deliberate — passing a typed nil would
	// make the hub's `log != nil` guard true and panic on Write.
	var logW io.Writer
	if logFile, err := os.OpenFile(c.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "acp-wrapper:", err)
	} else {
		logW = logFile
		defer logFile.Close()
	}

	// The ACP client is started and the socket is accepting: mark the session
	// running so a reconnecting TUI knows the transport is live. A failed update
	// here is non-fatal — the session is genuinely usable; we just log and press
	// on rather than tear down a working session over a metadata hiccup.
	if err := store.Write(c.sessionRecord(session.StatusRunning, createdAt, time.Now())); err != nil {
		fmt.Fprintln(os.Stderr, "acp-wrapper:", err)
	}
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: starting -> running took %s\n", c.SessionID, time.Since(createdAt))
	tr.Mark("agent_ready")
	tr.End(nil)

	// When the ACP client exits, the session's transport is gone: cancel the
	// context and close the listener so the accept loop unwinds.
	waitErr := make(chan error, 1)
	go func() {
		err := proc.Wait()
		cancel()
		ln.Close()
		waitErr <- err
	}()
	// When ctx is cancelled (signal, or proc-exit above), stop accepting.
	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	// Persistent sessions end on conditions other than "last client left".
	// endSession closes the ACP client's stdin — the same EOF the exit-when-empty
	// path uses — so the agent exits, proc.Wait cancels ctx, and serve unwinds.
	// The unblock watcher is stopped with ctx; both are idempotent via sync.Once.
	var endOnce sync.Once
	endSession := func(reason string) {
		endOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ending persistent session (%s)\n", c.SessionID, reason)
			_ = procStdin.Close()
		})
	}
	if c.Persistent && c.UnblockGrace > 0 {
		go watchUnblocked(ctx, c.ProjectPath, c.UnblockGrace, unblockPollInterval, func() { endSession("project no longer blocked") })
	}
	serve(ctx, ln, procStdin, procStdout, logW, serveOptions{
		exitWhenEmpty: c.ExitWhenEmpty,
		idleTimeout:   c.IdleTimeout,
		endIdle:       func() { endSession("idle timeout") },
		observe:       rec.observeFrame,
	})
	if m := rec.Model(); m != "" {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: agent ran under model %s (harness %s)\n", c.SessionID, m, c.Harness())
	}
	// Re-assert resolved_model/resolved_harness now that the agent can no
	// longer rewrite its task file, before the retention check and the
	// daemon's session-end handling read it.
	rec.flush()

	// The agent has exited: tear the sandbox down so per-task sandboxes don't
	// accumulate across a project's run — unless we're shutting down on a
	// signal, the task asked to keep it, or its final status warrants a
	// post-mortem (see removeSandboxOnExit). Do this before removing the session
	// dir so a failure there can't skip cleanup. A fresh context is required:
	// the run ctx above is already cancelled by the agent's exit, so reusing it
	// would kill `sbx rm` before it ran.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
	removeSandboxOnExit(cleanupCtx, execCommand, c, parentCtx.Err() != nil)
	cancelCleanup()

	// The ACP client has exited and the session's transport is gone: remove the
	// whole session directory (session.json and the socket together) so a
	// reconnecting TUI doesn't discover a dead session and dial a dead socket.
	if rmErr := store.Remove(c.SessionID); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		return fmt.Errorf("acpwrapper: remove session %s: %w", c.SessionID, rmErr)
	}

	procErr := <-waitErr
	// A non-nil proc error is only meaningful if we weren't deliberately
	// shutting down (signal/ctx cancel kills the child and surfaces as an
	// error we don't want to report as a failure).
	if procErr != nil && ctx.Err() == nil {
		return fmt.Errorf("acpwrapper: acp client exited: %w", procErr)
	}
	return nil
}

// serveOptions selects how a session ends. The zero value is persistent with no
// automatic end: the hub just bridges until the agent exits or ctx is cancelled.
type serveOptions struct {
	// exitWhenEmpty is orch's one-shot mode: shut the agent down when the last
	// client leaves (see hub.enableExitWhenEmpty).
	exitWhenEmpty bool
	// idleTimeout, when > 0 (persistent sessions), calls endIdle after that long
	// with no ACP traffic (see hub.watchIdle).
	idleTimeout time.Duration
	endIdle     func()
	// observe, when non-nil, sees every agent stdout frame (see hub.observe).
	observe func(frame []byte)
}

// serve bridges TUI connections on ln to the one sandboxed ACP client's stdio
// until the listener is closed. A single hub fans the ACP client's stdout out
// to every connected client and serializes each client's framed input into the
// ACP client's stdin, so several TUIs (including a watcher that reconnects
// later) share the same session without corrupting the newline-delimited
// JSON-RPC stream. See bridge.go for the framing/fan-out details.
//
// The stdout reader runs in its own goroutine; the accept loop registers each
// connection with the hub. When ln is closed (ctx cancelled or ACP client
// exited) the hub is torn down and serve returns. logW, when non-nil, receives a
// copy of every agent frame for reconnect replay (see hub.log).
func serve(ctx context.Context, ln net.Listener, procStdin io.WriteCloser, procStdout io.Reader, logW io.Writer, opts serveOptions) {
	h := newHub(procStdin, logW)
	h.observe = opts.observe
	if opts.exitWhenEmpty {
		h.enableExitWhenEmpty(procStdin)
	}
	if opts.idleTimeout > 0 && opts.endIdle != nil {
		go h.watchIdle(ctx, opts.idleTimeout, opts.endIdle)
	}
	// One reader drains the ACP client's stdout and broadcasts whole frames to
	// every connected client. It also tears the hub down on stdout EOF.
	go h.run(procStdout)
	for {
		conn, err := ln.Accept()
		if err != nil {
			h.shutdown() // listener closed: ctx cancelled or ACP client exited
			return
		}
		h.add(conn)
	}
}

// unblockPollInterval is how often a persistent session re-reads its project
// file to see whether the block it was summoned for has been resolved. A var so
// tests can shorten it.
var unblockPollInterval = 2 * time.Second

// unblockTracker turns a stream of "is the project blocked right now?"
// observations into "has it been unblocked for the whole grace period?". The
// clock starts at the first unblocked observation and resets whenever the
// project is blocked again, so a quick re-block (a second failure while the wolf
// is still wrapping up) keeps the conversation alive.
type unblockTracker struct {
	grace time.Duration
	since time.Time // zero while blocked
}

// observe records one observation at now and reports whether the grace period
// has fully elapsed with the project continuously unblocked.
func (t *unblockTracker) observe(now time.Time, blocked bool) bool {
	if blocked {
		t.since = time.Time{}
		return false
	}
	if t.since.IsZero() {
		t.since = now
	}
	return now.Sub(t.since) >= t.grace
}

// watchUnblocked polls the project file at path every interval and calls end
// once the project has been out of status:blocked for grace (see Config.
// UnblockGrace). A file that exists but can't be read or parsed right now — most
// likely caught mid-write by the very agent we're watching — is skipped without
// advancing or resetting the clock; a file that is gone counts as unblocked
// (there is nothing left for the wolf to unblock). Returns after calling end, or
// when ctx is done.
func watchUnblocked(ctx context.Context, path string, grace, interval time.Duration, end func()) {
	tr := unblockTracker{grace: grace}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			p, err := project.Load(path)
			switch {
			case err == nil:
				if tr.observe(now, p.Status == project.StatusBlocked) {
					end()
					return
				}
			case errors.Is(err, fs.ErrNotExist):
				if tr.observe(now, false) {
					end()
					return
				}
			}
		}
	}
}
