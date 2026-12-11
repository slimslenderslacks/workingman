package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// A sandboxed interactive tab opens before its sandbox is set up, so the user
// sees it about a second after asking instead of after the gateway, `sbx
// create` and the signing preflight (seconds, much longer on a first image
// pull). The daemon keeps doing the setup — it owns the secrets and the MCP
// gateway — and hands the tab its progress and its outcome through a private
// directory (0700) that only the two of them use:
//
//	progress  lines appended as setup goes, printed by the tab as they land;
//	ready     a `set -- 'sbx' 'run' ...` line, the attach command (argv
//	          shell-quoted, written atomically): the tab sources it and runs it;
//	failed    the setup error (written atomically): the tab prints it and
//	          does not attach.
//
// The tab removes the directory once it has read the outcome. It also gives
// up when the daemon process it was opened by is gone, so a daemon restart
// mid-setup does not leave it waiting forever.

// bootstrapScript is the tab's command for a sandboxed session. $0 is the
// banner, $1 the exit notice, $2 the handoff directory, $3 the daemon's pid.
// Like cleanExitScript it runs the attach command as a child and always exits
// 0.
const bootstrapScript = `if [ -n "$0" ]; then printf '%s\n\n' "$0"; fi; n=$1; d=$2; p=$3; shift 3; shown=0; ` +
	`while :; do end=; if [ -f "$d/ready" ] || [ -f "$d/failed" ]; then end=1; elif ! kill -0 "$p" 2>/dev/null; then end=gone; fi; ` +
	`if [ -f "$d/progress" ]; then total=$(wc -l < "$d/progress" | tr -d ' '); ` +
	`if [ "$total" -gt "$shown" ]; then sed -n "$((shown + 1)),${total}p" "$d/progress"; shown=$total; fi; fi; ` +
	`if [ -n "$end" ]; then break; fi; sleep 0.2; done; ` +
	`if [ ! -f "$d/ready" ]; then ` +
	`if [ -f "$d/failed" ]; then msg=$(cat "$d/failed"); else msg="the orch daemon exited before the sandbox was set up"; fi; rm -rf "$d"; ` +
	`printf '\nSetup failed; the session was not started:\n%s\n\nPress Enter to close this tab.\n' "$msg"; read _; exit 0; fi; ` +
	`. "$d/ready"; rm -rf "$d"; "$@"; ` +
	`if [ -n "$n" ]; then printf '\n%s\n\nPress Enter to close this tab.\n' "$n"; read _; fi; exit 0`

// tabBootstrap is the daemon's end of one tab's handoff directory.
type tabBootstrap struct {
	dir string
}

// newTabBootstrap makes a fresh handoff directory under Runner.BootstrapDir
// (default: the OS temp dir).
func (r *Runner) newTabBootstrap() (*tabBootstrap, error) {
	root := r.BootstrapDir
	if root == "" {
		root = os.TempDir()
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("runner: tab bootstrap dir: %w", err)
	}
	dir, err := os.MkdirTemp(root, "orch-tab-")
	if err != nil {
		return nil, fmt.Errorf("runner: tab bootstrap dir: %w", err)
	}
	return &tabBootstrap{dir: dir}, nil
}

// command is the tab's command: banner, then progress until setup ends, then
// the attach command and the exit notice.
func (b *tabBootstrap) command(banner, notice string) []string {
	return []string{"sh", "-c", bootstrapScript, banner, notice, b.dir, strconv.Itoa(os.Getpid())}
}

// step shows one line of progress in the tab.
func (b *tabBootstrap) step(msg string) {
	f, err := os.OpenFile(filepath.Join(b.dir, "progress"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString("→ " + strings.ReplaceAll(msg, "\n", " ") + "\n")
}

// ready hands the tab its attach command.
func (b *tabBootstrap) ready(argv []string) error {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return b.write("ready", "set -- "+strings.Join(q, " ")+"\n")
}

// fail tells the tab setup failed with err; it shows the error and exits.
func (b *tabBootstrap) fail(err error) {
	_ = b.write("failed", err.Error()+"\n")
}

// discard removes the directory of a tab that was never opened.
func (b *tabBootstrap) discard() { _ = os.RemoveAll(b.dir) }

func (b *tabBootstrap) write(name, content string) error {
	tmp, err := os.CreateTemp(b.dir, "."+name+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(content)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("runner: write tab %s: %v %v", name, werr, cerr)
	}
	return os.Rename(tmp.Name(), filepath.Join(b.dir, name))
}

// TabAttachCommand returns the command a sandboxed interactive tab attaches
// with, read from its handoff directory: the `sbx run ...` argv once setup
// succeeded, nil while it is pending, after it failed, or when command is not
// a bootstrap tab's (then command itself, minus any clean-exit wrapper, is
// what the tab runs). For tests and diagnostics.
func TabAttachCommand(command []string) []string {
	if len(command) < 7 || command[0] != "sh" || command[1] != "-c" || command[2] != bootstrapScript {
		if len(command) > 5 && command[0] == "sh" && command[1] == "-c" && command[2] == cleanExitScript {
			return command[5:]
		}
		return command
	}
	ready := filepath.Join(command[5], "ready")
	if _, err := os.Stat(ready); err != nil {
		return nil
	}
	out, err := exec.Command("sh", "-c", `. "$0"; printf '%s\0' "$@"`, ready).Output()
	if err != nil {
		return nil
	}
	argv := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	return argv
}

// TabSetupError reads the setup error a bootstrap tab was handed, "" when
// there is none (yet). For tests and diagnostics.
func TabSetupError(command []string) string {
	if len(command) < 7 || command[2] != bootstrapScript {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(command[5], "failed"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// failedTabs are the interactive tabs whose setup failed and that are still
// showing the error, by runner and session name (see rememberFailedTab). It
// lives outside Runner so a Runner stays copyable.
var failedTabs = struct {
	sync.Mutex
	m map[failedTabKey]agent.Session
}{m: map[failedTabKey]agent.Session{}}

type failedTabKey struct {
	r    *Runner
	name string
}

// rememberFailedTab keeps the session of a tab whose setup failed: it stays
// open showing the error until the user presses Enter, and a retry must not
// mistake it for a live session and just focus it.
func (r *Runner) rememberFailedTab(name string, sess agent.Session) {
	if sess == nil {
		return
	}
	failedTabs.Lock()
	defer failedTabs.Unlock()
	failedTabs.m[failedTabKey{r, name}] = sess
}

// closeFailedTab closes the named session's tab if it is one whose setup
// failed (see rememberFailedTab), and waits briefly for it to go.
func (r *Runner) closeFailedTab(name string) {
	failedTabs.Lock()
	sess, ok := failedTabs.m[failedTabKey{r, name}]
	delete(failedTabs.m, failedTabKey{r, name})
	failedTabs.Unlock()
	if !ok {
		return
	}
	_ = sess.Close()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if open, known := r.InteractiveTabOpen(name); !known || !open {
			return
		}
	}
}

// failedTabOpen reports whether the named session's tab is remembered as a
// failed one. For tests.
func (r *Runner) failedTabOpen(name string) bool {
	failedTabs.Lock()
	defer failedTabs.Unlock()
	_, ok := failedTabs.m[failedTabKey{r, name}]
	return ok
}

// checkSandboxConflict fails with a *SandboxConflictError when a sandbox
// named name exists with other mounts — the NoRecreate check of
// ensureSessionSandbox, done before a tab opens so a rejected request opens
// none. It returns the list for the setup to reuse (non-nil, possibly
// empty). A failed `sbx ls` is left for the setup to report: nil, no error.
func (r *Runner) checkSandboxConflict(ctx context.Context, name string, workspaces []string) ([]sbx.Sandbox, error) {
	list, err := r.tracedSbxRunClient(ctx).List(ctx)
	if err != nil {
		return nil, nil
	}
	if list == nil {
		list = []sbx.Sandbox{}
	}
	for _, s := range list {
		if s.Name == name && !sameWorkspaceSet(s.Workspaces, workspaces) {
			return nil, &SandboxConflictError{Name: name, Existing: s.Workspaces, Wanted: workspaces}
		}
	}
	return list, nil
}
