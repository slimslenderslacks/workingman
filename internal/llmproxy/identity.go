package llmproxy

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// Identity is what the proxy knows about the sandbox a call came from.
// Only Sandbox is always set.
type Identity struct {
	Sandbox string
	// Session is the orch session id.
	Session string
	// Kind is the agent kind (task, commit, wolf, …).
	Kind string
	// Project is the work stream (project) name.
	Project string
	// Task is the task name.
	Task string
}

// Resolver maps a sandbox name to an [Identity]. A miss is never an error:
// it returns an Identity holding only the sandbox name.
type Resolver interface {
	Resolve(sandbox string) Identity
}

// sessionLister is session.Store's List, the seam tests replace.
type sessionLister interface {
	List() ([]session.Session, error)
}

// SessionResolver resolves sandbox names from the session.json records
// under a sessions root. It caches a scan for CacheTTL and rescans on a miss
// (at most once per second). It is safe for concurrent use.
type SessionResolver struct {
	store    sessionLister
	ttl      time.Duration
	now      func() time.Time
	taskName func(path string) string

	mu       sync.Mutex
	bySbx    map[string]Identity
	scanned  time.Time
	tasks    map[string]string // task path → name
	lastMiss time.Time
}

// DefaultResolverTTL is how long a scan of the sessions root is reused.
const DefaultResolverTTL = 5 * time.Second

// NewSessionResolver returns a resolver over store.
func NewSessionResolver(store session.Store) *SessionResolver {
	return newSessionResolver(store)
}

func newSessionResolver(store sessionLister) *SessionResolver {
	return &SessionResolver{
		store:    store,
		ttl:      DefaultResolverTTL,
		now:      time.Now,
		taskName: loadTaskName,
		tasks:    map[string]string{},
	}
}

// Resolve implements [Resolver].
func (r *SessionResolver) Resolve(sandbox string) Identity {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if r.bySbx == nil || now.Sub(r.scanned) > r.ttl {
		r.scan(now)
	}
	if id, ok := r.bySbx[sandbox]; ok {
		return id
	}
	if now.Sub(r.lastMiss) >= time.Second && now.Sub(r.scanned) > 0 {
		r.lastMiss = now
		r.scan(now)
		if id, ok := r.bySbx[sandbox]; ok {
			return id
		}
	}
	return fromName(sandbox)
}

// scan rebuilds the sandbox index. Newer sessions win when two records
// name the same sandbox (List is oldest first).
func (r *SessionResolver) scan(now time.Time) {
	r.scanned = now
	sessions, err := r.store.List()
	if err != nil {
		if r.bySbx == nil {
			r.bySbx = map[string]Identity{}
		}
		return
	}
	idx := make(map[string]Identity, len(sessions))
	for _, s := range sessions {
		if s.SandboxName == "" {
			continue
		}
		id := Identity{Sandbox: s.SandboxName, Session: s.ID, Kind: s.Kind}
		if s.ProjectPath != "" {
			id.Project = filepath.Base(filepath.Dir(s.ProjectPath))
		}
		if s.TaskPath != "" {
			name, ok := r.tasks[s.TaskPath]
			if !ok {
				name = r.taskName(s.TaskPath)
				r.tasks[s.TaskPath] = name
			}
			id.Task = name
		}
		if id.Project == "" {
			id.Project = fromName(s.SandboxName).Project
		}
		idx[s.SandboxName] = id
	}
	r.bySbx = idx
}

// fromName is what the name alone says: a `:session` sandbox
// (session-<work-stream>) names its work stream.
func fromName(sandbox string) Identity {
	id := Identity{Sandbox: sandbox}
	if ws, ok := strings.CutPrefix(sandbox, "session-"); ok && ws != "" {
		id.Project = ws
		id.Kind = "session"
	}
	return id
}

// loadTaskName reads a task file's name, falling back to its base name
// without the extension (filenames may carry sort prefixes).
func loadTaskName(path string) string {
	if t, err := task.Load(path); err == nil && t.Name != "" {
		return t.Name
	}
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
