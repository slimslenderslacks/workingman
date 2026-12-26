package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// FileName is the metadata file written inside each session directory.
const FileName = "session.json"

// LockName is the lock file beside session.json that serializes
// read-modify-writes of the record (see Store.CompareAndSwapPromptCount).
const LockName = "session.lock"

// SocketName is the unix-domain socket the acp-wrapper exposes inside each
// session directory and that the TUI dials to reconnect over ACP. It lives here
// so the layout has a single source of truth shared by writer and reader.
const SocketName = "agent.sock"

// Status is the lifecycle state of an ACP session as recorded in session.json.
// It is what a restarting TUI uses to decide whether a discovered session is
// still worth reconnecting to.
type Status string

const (
	// StatusStarting is written before the sandbox/ACP client is confirmed up.
	StatusStarting Status = "starting"
	// StatusRunning means the ACP client is live and the socket is accepting
	// connections — the TUI should reconnect and resume watching.
	StatusRunning Status = "running"
	// StatusExited means the ACP client finished cleanly; the socket is gone.
	StatusExited Status = "exited"
	// StatusFailed means the session ended in error.
	StatusFailed Status = "failed"
)

// Session is the typed representation of session.json: everything a restarting
// TUI needs to rediscover an ACP session and reconnect to it without the writer
// being alive to consult. Unknown JSON fields are ignored on read so the schema
// can grow without breaking older readers.
type Session struct {
	// ID uniquely identifies the session and names its directory. It is a
	// single path segment (no separators, not "." or "..").
	ID string `json:"id"`

	// SandboxName is the sbx sandbox backing this session (e.g. acp-<id>). The
	// TUI checks whether this sandbox still exists before trusting the socket;
	// if the sandbox is gone the session is stale and gets cleaned up.
	SandboxName string `json:"sandbox_name"`

	// SandboxID is sbx's own identifier for the sandbox, when known. Optional —
	// SandboxName is the primary handle.
	SandboxID string `json:"sandbox_id,omitempty"`

	// Status is the session's lifecycle state. See the Status constants.
	Status Status `json:"status"`

	// CreatedAt is when the session directory was first written.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is when session.json was last written. Lets a reader prefer the
	// freshest record and reason about staleness.
	UpdatedAt time.Time `json:"updated_at,omitempty"`

	// SocketPath is the absolute path of agent.sock — the ACP transport the TUI
	// reconnects to. Recorded explicitly so the reader doesn't have to re-derive
	// the layout.
	SocketPath string `json:"socket_path"`

	// Workspaces are the host paths mounted into the sandbox; the first is the
	// ACP client's working directory. Surfaced so the TUI can label the session.
	Workspaces []string `json:"workspaces,omitempty"`

	// Kit is the sbx kit reference layered onto the sandbox, if any. Optional context
	// for diagnostics and for relaunching an equivalent wrapper.
	Kit string `json:"kit,omitempty"`

	// Harness is the name of the agent harness the session runs under
	// (task.HarnessDefault, the claude ACP image, today) and Template the sbx
	// template its sandbox is created from (the `sbx create -t` image, or
	// "claude" for the stock template). Written by the runner at launch.
	Harness  string `json:"harness,omitempty"`
	Template string `json:"template,omitempty"`

	// PromptVersion is the short template version of the instructions the
	// session was sent (prompts.Rendered.ShortVersion): written by the runner
	// at launch and, once prompts reload mid-session, updated to the version
	// delivered — what was sent, not what the agent confirmed
	// (docs/proposals/agent-extensibility.md X.3, X.4). Write keeps it when a
	// writer leaves it empty, so acp-wrapper's own rewrites, which know nothing
	// of prompts, do not drop it.
	PromptVersion string `json:"prompt_version,omitempty"`

	// LogPath, when set, is the file the wrapper appends the raw ACP stream to.
	// A reconnecting TUI can replay it to rebuild scrollback the live socket no
	// longer carries (the socket only resumes the stream from "now").
	LogPath string `json:"log_path,omitempty"`

	// PromptCount is how many prompts have been sent to the agent so far — a
	// cheap pointer into the prompt history for the TUI to show without parsing
	// the whole log. Going from 0 to 1 is the claim on the opening prompt: the
	// daemon and the TUI both take it with ClaimOpeningPrompt before they send,
	// so only one of them ever does.
	PromptCount int `json:"prompt_count,omitempty"`

	// ProjectPath is the absolute path to the project.yaml driving this
	// session. Every ACP-routed kind (project, planning, task, commit) belongs
	// to exactly one project and is tracked by the daemon under this same
	// path, so a restarting daemon uses it to reconcile its in-memory session
	// map with whatever is still running on disk — see the daemon package's
	// startup reconciliation. Empty for records written before this field
	// existed.
	ProjectPath string `json:"project_path,omitempty"`

	// TaskPath is the absolute path to the task's YAML file, set only for task
	// and commit agents (empty for planning/project). Recorded verbatim rather
	// than derived from the task's name because task filenames may carry sort
	// prefixes ("00-register-repo.yaml") that don't match it; a reconciling
	// daemon reads the task's name from this file when it needs one to display.
	TaskPath string `json:"task_path,omitempty"`

	// Kind is the agent.Kind string ("project", "planning", "task", "commit")
	// this session is running. Lets a restarting daemon dispatch the right
	// session-end handling once it reconnects to a session it did not launch.
	Kind string `json:"kind,omitempty"`

	// Persistent is true for a conversational session (the wolf): the wrapper
	// keeps it open across client disconnects and ends it only when the agent
	// exits, the project leaves `blocked`, or it goes idle (see
	// acpwrapper.Config.Persistent). The TUI keys off this to keep a watcher
	// attached after the opening turn and to let a human type into the tab,
	// rather than treating the first completed turn as the end of the session.
	Persistent bool `json:"persistent,omitempty"`

	// SigningBroken is true when this session's commit signing was disabled at
	// runtime because the SSH agent sbx forwards into the sandbox proved to
	// hold no key (acpwrapper's signingPreflight failed). Commits still
	// succeed — just unsigned — so this is the durable, greppable record of the
	// degradation for a human or the daemon to surface, rather than relying on
	// whoever happened to be tailing acp-wrapper's stderr at the time.
	SigningBroken bool `json:"signing_broken,omitempty"`

	// Error is why the session failed, set alongside StatusFailed when the
	// wrapper gave up before the agent ever ran (sandbox create failed, a
	// preflight failed, ...). The TUI shows it on the session's tab and the
	// daemon folds it into the project's blocked_reason, so a session that
	// never started is not mistaken for one that is still starting.
	Error string `json:"error,omitempty"`
}

// validID reports whether id is usable as a single-segment directory name.
// Mirrors acp-wrapper's session-id validation so writer and reader agree on
// what a legal id is.
func validID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("session: id is required")
	}
	if id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("session: invalid id %q: must be a single path segment", id)
	}
	return nil
}

// Store is a sessions root on disk. All path derivation and the read/write/list
// helpers hang off it so the layout is defined in exactly one place.
type Store struct {
	// Root is the parent of every session directory.
	Root string
}

// DefaultRoot is the sessions root used when none is configured:
// ~/.workingman/sessions.
func DefaultRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("session: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".workingman", "sessions"), nil
}

// NewStore returns a Store rooted at root, falling back to DefaultRoot when root
// is empty. The returned Root is absolute.
func NewStore(root string) (Store, error) {
	if strings.TrimSpace(root) == "" {
		def, err := DefaultRoot()
		if err != nil {
			return Store{}, err
		}
		root = def
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Store{}, fmt.Errorf("session: sessions root %q: %w", root, err)
	}
	return Store{Root: abs}, nil
}

// Dir is the directory holding a session's metadata and socket.
func (s Store) Dir(id string) string { return filepath.Join(s.Root, id) }

// Path is the session.json file for the given session id.
func (s Store) Path(id string) string { return filepath.Join(s.Dir(id), FileName) }

// SocketPath is the agent.sock for the given session id.
func (s Store) SocketPath(id string) string { return filepath.Join(s.Dir(id), SocketName) }

// Write atomically persists sess to <Root>/<sess.ID>/session.json, creating the
// session directory if needed. It writes a temp file in the same directory and
// renames it into place, so a concurrent reader never sees a partial file. If
// sess.SocketPath is empty it is defaulted to the store's socket path; if
// CreatedAt is zero the caller is responsible for stamping it (Write does not
// invent timestamps). An empty PromptVersion keeps the one already on disk.
func (s Store) Write(sess Session) error {
	if err := validID(sess.ID); err != nil {
		return err
	}
	if sess.SocketPath == "" {
		sess.SocketPath = s.SocketPath(sess.ID)
	}
	if sess.PromptVersion == "" {
		if prev, err := readFile(s.Path(sess.ID)); err == nil {
			sess.PromptVersion = prev.PromptVersion
		}
	}

	dir := s.Dir(sess.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("session: create dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("session: marshal %s: %w", sess.ID, err)
	}
	data = append(data, '\n')

	return atomicWrite(s.Path(sess.ID), data)
}

// atomicWrite writes data to a temp file in the destination directory, fsyncs
// it, then renames it over path. The rename is atomic on POSIX filesystems, so
// a reader observes either the old file or the fully written new one — never a
// truncated mix. The temp file is removed on any error before the rename.
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		return fmt.Errorf("session: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup if we bail before the rename; harmless after it
	// (the temp name no longer exists).
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("session: write temp %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("session: sync temp %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("session: close temp %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("session: rename %s -> %s: %w", tmpName, path, err)
	}
	return nil
}

// Read loads and decodes the session.json for the given session id. A missing
// file is reported with an error satisfying errors.Is(err, fs.ErrNotExist) so
// callers can distinguish "no such session" from a corrupt one.
func (s Store) Read(id string) (Session, error) {
	if err := validID(id); err != nil {
		return Session{}, err
	}
	return readFile(s.Path(id))
}

func readFile(path string) (Session, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		// Pass fs.ErrNotExist through unwrapped enough for errors.Is.
		return Session{}, fmt.Errorf("session: read %s: %w", path, err)
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return Session{}, fmt.Errorf("session: decode %s: %w", path, err)
	}
	return sess, nil
}

// CompareAndSwapPromptCount sets the session's PromptCount to new if it is
// old, and reports whether it did. The read, compare and write happen under an
// exclusive flock on the session's LockName file, so two callers — in one
// process or in two (the daemon and a TUI) — never both see old and both
// write. A missing session is reported with an error satisfying
// errors.Is(err, fs.ErrNotExist); the session directory is never created.
//
// Only callers of this method take the lock. That is enough because the other
// writer, acp-wrapper, writes session.json only up to StatusRunning (or
// StatusFailed), before any client is connected, and callers wait for
// StatusRunning before they claim a prompt.
func (s Store) CompareAndSwapPromptCount(id string, old, new int) (bool, error) {
	if err := validID(id); err != nil {
		return false, err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return false, err
	}
	defer unlock()

	rec, err := readFile(s.Path(id))
	if err != nil {
		return false, err
	}
	if rec.PromptCount != old {
		return false, nil
	}
	rec.PromptCount = new
	rec.UpdatedAt = time.Now()
	if err := s.Write(rec); err != nil {
		return false, err
	}
	return true, nil
}

// SetPromptVersion records version as the session's PromptVersion: the
// prompt a mid-session reload sent it (docs/proposals/agent-extensibility.md
// X.3). It takes the lock CompareAndSwapPromptCount takes, so neither loses
// the other's write. A missing session is reported as there.
func (s Store) SetPromptVersion(id, version string) error {
	if err := validID(id); err != nil {
		return err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return err
	}
	defer unlock()

	rec, err := readFile(s.Path(id))
	if err != nil {
		return err
	}
	if rec.PromptVersion == version {
		return nil
	}
	rec.PromptVersion = version
	rec.UpdatedAt = time.Now()
	return s.Write(rec)
}

// ClaimOpeningPrompt takes the right to send a session's opening prompt by
// moving PromptCount from 0 to 1. It reports false when someone else already
// took it (or the session was prompted before), in which case the caller must
// not send the opening prompt. Claim first, then send: claiming after the turn
// would let two clients both see 0 and both prompt.
func (s Store) ClaimOpeningPrompt(id string) (bool, error) {
	return s.CompareAndSwapPromptCount(id, 0, 1)
}

// lock takes the exclusive flock on the session's lock file and returns the
// function that releases it. flock locks belong to the open file, so two opens
// in one process exclude each other just as two processes do.
func (s Store) lock(id string) (func(), error) {
	path := filepath.Join(s.Dir(id), LockName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("session: open lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("session: lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil // closing the descriptor releases the flock
}

// List discovers every session under the store's root and returns the ones with
// a readable session.json, sorted by CreatedAt (oldest first, ties broken by
// ID) for stable display. A missing root is not an error — it means no sessions
// yet, so List returns an empty slice. Directories without a session.json, or
// whose session.json is unreadable/corrupt, are skipped rather than failing the
// whole listing, so one bad session can't hide the others from the TUI.
func (s Store) List() ([]Session, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("session: read sessions root %s: %w", s.Root, err)
	}

	out := make([]Session, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sess, err := readFile(filepath.Join(s.Root, e.Name(), FileName))
		if err != nil {
			// No metadata (or unreadable): not a session we can reconnect to.
			continue
		}
		out = append(out, sess)
	}

	sortByCreatedAt(out)
	return out, nil
}

// Remove deletes a session's entire directory (session.json, socket, and any
// logs). Used by the writer when the sandbox exits and by the TUI to clean up a
// session whose sandbox is gone. A missing directory is not an error.
func (s Store) Remove(id string) error {
	if err := validID(id); err != nil {
		return err
	}
	if err := os.RemoveAll(s.Dir(id)); err != nil {
		return fmt.Errorf("session: remove %s: %w", s.Dir(id), err)
	}
	return nil
}

// sortByCreatedAt orders sessions oldest-first, breaking ties by ID so the
// result is fully deterministic — matching the daemon's live-session ordering so
// the two panes line up.
func sortByCreatedAt(ss []Session) {
	sort.Slice(ss, func(i, j int) bool {
		if ss[i].CreatedAt.Equal(ss[j].CreatedAt) {
			return ss[i].ID < ss[j].ID
		}
		return ss[i].CreatedAt.Before(ss[j].CreatedAt)
	})
}
