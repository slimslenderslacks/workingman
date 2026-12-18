package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// Concierge executor (docs/explanation/concierge.md §6). Like the Step-Up executor it
// takes one request at a time from requests/, enforces every limit itself and
// writes results/<id>.yaml: first "pending", then the final status. The
// request file is removed once its result is written.

// ConciergeRequestVersion is the request format version.
const ConciergeRequestVersion = 1

// Ops, the request's op: field.
const (
	opLaunchInteractiveSandbox = "launch_interactive_sandbox"
	opDeleteInteractiveSandbox = "delete_interactive_sandbox"
)

// Result statuses.
const (
	conciergePending     = "pending"
	conciergeOpened      = "opened"
	conciergeAlreadyOpen = "already_open"
	conciergeDeleted     = "deleted"
	conciergeRejected    = "rejected"
	conciergeFailed      = "failed"
)

const (
	conciergeMaxRequest   = 64 << 10
	conciergeMaxReason    = 500
	conciergeMaxOutput    = 16 << 10
	defaultConciergePoll  = 2 * time.Second
	defaultConciergeLimit = 6
	// defaultConciergeDeleteLimit caps deletes per hour, apart from (and far
	// above) launches: a delete creates nothing, and a user tidying up may
	// drop many exited sandboxes at once.
	defaultConciergeDeleteLimit = 30
	conciergeRateWindow         = time.Hour
	// conciergeMaxDeleteName bounds spec.name of a delete; it only ever
	// looks up a tracked session.
	conciergeMaxDeleteName = 128
	// defaultConciergeSettle is how long a request file may stay empty or
	// unparseable (a write in progress) before it is rejected.
	defaultConciergeSettle = 10 * time.Second
)

var conciergeID = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,64}$`)

// conciergeRequest is requests/<id>.yaml. Spec is decoded, strictly, into
// the op's own spec type: Launch or Delete.
type conciergeRequest struct {
	Version int       `yaml:"version"`
	ID      string    `yaml:"id"`
	Op      string    `yaml:"op"`
	Spec    yaml.Node `yaml:"spec"`
	Reason  string    `yaml:"reason"`

	Launch conciergeLaunchSpec `yaml:"-"`
	Delete conciergeDeleteSpec `yaml:"-"`
}

// conciergeLaunchSpec is the spec of launch_interactive_sandbox.
type conciergeLaunchSpec struct {
	Name        string   `yaml:"name"`
	Harness     string   `yaml:"harness"`
	Model       string   `yaml:"model"`
	StaticMCPs  []string `yaml:"static_mcps"`
	DynamicMCPs *bool    `yaml:"dynamic_mcps"`
	Workspaces  []string `yaml:"workspaces"`
	Cwd         string   `yaml:"cwd"`
	Replace     bool     `yaml:"replace"`
	Placement   string   `yaml:"placement"`
	// Schedulable adds post-office and the schedulable system prompt
	// (docs/explanation/schedulable-sandboxes.md §5.1).
	Schedulable bool `yaml:"schedulable"`
}

// conciergeDeleteSpec is the spec of delete_interactive_sandbox: the tracked
// session's name (choices.json sandboxes[].name, e.g. ix-foo), or a concierge
// sandbox's bare name (foo).
type conciergeDeleteSpec struct {
	Name string `yaml:"name"`
}

// conciergeResult is results/<id>.yaml.
type conciergeResult struct {
	ID       string    `yaml:"id"`
	Status   string    `yaml:"status"`
	Detail   string    `yaml:"detail"`
	Sandbox  string    `yaml:"sandbox,omitempty"`
	Tab      string    `yaml:"tab,omitempty"`
	Warnings []string  `yaml:"warnings"`
	At       time.Time `yaml:"at"`
}

type conciergeExecutor struct {
	d        *Daemon
	cfg      ConciergeConfig
	dir      string
	home     string
	protect  []string // subtrees (and their ancestors) no workspace may touch
	now      func() time.Time
	log      *audit.Logger
	mu       sync.Mutex // one launch at a time: two would both run `sbx create`
	launches []time.Time
	deletes  []time.Time
	lastHash [32]byte
	// notReady records when each request file was first seen empty or
	// syntactically unparseable. Only the drain goroutine touches it.
	notReady map[string]time.Time
	settle   time.Duration // zero means defaultConciergeSettle
}

func (e *conciergeExecutor) requests() string { return filepath.Join(e.dir, ConciergeRequestsDir) }
func (e *conciergeExecutor) results() string  { return filepath.Join(e.dir, ConciergeResultsDir) }
func (e *conciergeExecutor) info() string     { return filepath.Join(e.dir, ConciergeInfoDir) }

func (d *Daemon) newConciergeExecutor() (*conciergeExecutor, error) {
	c := d.concierge
	home := c.cfg.Home
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return nil, err
		}
	}
	now := c.cfg.Now
	if now == nil {
		now = d.clock
	}
	protect := []string{filepath.Join(home, ".ssh"), filepath.Join(home, ".config"), filepath.Join(home, ".workingman"), c.dir}
	if root, err := d.runner.ResolveSessionsRoot(); err == nil {
		protect = append(protect, root)
	}
	return &conciergeExecutor{d: d, cfg: c.cfg, dir: c.dir, home: home, protect: protect, now: now, log: d.audit}, nil
}

// loop serves requests/ until ctx is done.
func (e *conciergeExecutor) loop(ctx context.Context) {
	poll := e.cfg.ExecPoll
	if poll <= 0 {
		poll = defaultConciergePoll
	}
	for _, dir := range []string{e.requests(), e.results(), e.info()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			e.log.Log("concierge_exec_error", "err", err.Error())
		}
	}
	// The agent writes requests; nothing else may pre-empt the result dir.
	_ = os.Chmod(e.requests(), 0o777)
	var events <-chan fsnotify.Event
	if w, err := fsnotify.NewWatcher(); err == nil {
		defer w.Close()
		if err := w.Add(e.requests()); err == nil {
			events = w.Events
		}
		// The summon marker lands in the concierge dir itself.
		_ = w.Add(e.dir)
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		e.consumeSummon(ctx)
		e.refreshChoices(ctx)
		e.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-events:
		case <-tick.C:
		}
	}
}

func (e *conciergeExecutor) drain(ctx context.Context) {
	entries, err := os.ReadDir(e.requests())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			e.log.Log("concierge_exec_error", "err", err.Error())
		}
		return
	}
	for _, ent := range entries {
		name := ent.Name()
		if ctx.Err() != nil || ent.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		e.handle(ctx, name)
	}
}

// handle processes requests/<name> to its result and removes it.
func (e *conciergeExecutor) handle(ctx context.Context, name string) {
	path := filepath.Join(e.requests(), name)
	id := strings.TrimSuffix(name, ".yaml")
	if !conciergeID.MatchString(id) {
		e.log.Log("concierge_rejected", "file", name, "error", "request file name is not req_<id>.yaml")
		_ = os.Remove(path)
		return
	}
	resultPath := filepath.Join(e.results(), id+".yaml")
	if _, err := os.Stat(resultPath); err == nil {
		e.log.Log("concierge_rejected", "id", id, "error", "duplicate request id")
		_ = os.Remove(path)
		return
	}
	if e.stillWriting(id, path) {
		return
	}
	// The sandbox's lifecycle trace counts from here, the pickup: waiting
	// for the one-request-at-a-time lock is part of what the requester waits
	// for.
	picked := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	var res conciergeResult
	req, turnedDown := e.load(id, path)
	if turnedDown == nil && req.Op == opDeleteInteractiveSandbox {
		// A delete creates no sandbox, so it has no lifecycle trace.
		res = e.deleteSandbox(ctx, id, req)
	} else {
		tr := lifecycle.New(lifecycle.Options{Kind: "concierge", Start: picked, Now: e.now, Logf: e.d.lifecycleLogf})
		if turnedDown != nil {
			res = *turnedDown
		} else {
			res = e.launch(lifecycle.With(ctx, tr), id, req, resultPath)
		}
		// A request turned down before the launch never reached the runner.
		if res.Status != conciergeOpened && res.Status != conciergeAlreadyOpen {
			tr.End(errors.New(string(res.Status) + ": " + res.Detail))
		}
	}
	res.At = e.now().UTC()
	if res.Warnings == nil {
		res.Warnings = []string{}
	}
	if err := writeYAMLAtomic(resultPath, res); err != nil {
		// Leave the request: it is retried on the next pass.
		e.log.Log("concierge_exec_error", "id", id, "err", err.Error())
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.log.Log("concierge_exec_error", "id", id, "err", err.Error())
	}
}

// stillWriting reports whether the request file looks mid-write: empty, or
// failing to parse as YAML (truncated). Such a file is left for a later scan
// until it has stayed that way for the settle time; after that it falls
// through to process, which rejects it. A complete file with a bad field
// (a type error) is not mid-write and is never held back.
func (e *conciergeExecutor) stillWriting(id, path string) bool {
	data, err := readCapped(path, conciergeMaxRequest)
	if err != nil {
		return false
	}
	var probe conciergeRequest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err = dec.Decode(&probe)
	var typeErr *yaml.TypeError
	if err == nil || errors.As(err, &typeErr) {
		delete(e.notReady, id)
		return false
	}
	now := e.now()
	first, seen := e.notReady[id]
	if !seen {
		if e.notReady == nil {
			e.notReady = map[string]time.Time{}
		}
		e.notReady[id] = now
		first = now
	}
	settle := e.settle
	if settle <= 0 {
		settle = defaultConciergeSettle
	}
	if now.Sub(first) < settle {
		return true
	}
	delete(e.notReady, id)
	e.log.Log("concierge_exec_error", "id", id, "err", "request file still unparseable after "+settle.String())
	return false
}

func reject(id, format string, args ...any) conciergeResult {
	return conciergeResult{ID: id, Status: conciergeRejected, Detail: fmt.Sprintf(format, args...)}
}

// load checks the kill file and reads and parses one request. A request
// turned down here comes back as its result.
func (e *conciergeExecutor) load(id, path string) (conciergeRequest, *conciergeResult) {
	turnDown := func(format string, args ...any) (conciergeRequest, *conciergeResult) {
		res := reject(id, format, args...)
		return conciergeRequest{}, &res
	}
	if _, err := os.Stat(filepath.Join(e.dir, conciergeKillFile)); err == nil {
		e.log.Log("concierge_rejected", "id", id, "error", "disabled")
		return turnDown("the concierge is disabled (kill file present)")
	}
	data, err := readCapped(path, conciergeMaxRequest)
	if err != nil {
		return turnDown("read request: %v", err)
	}
	req, err := parseConciergeRequest(data, id)
	if err != nil {
		e.log.Log("concierge_rejected", "id", id, "error", err.Error())
		return turnDown("%v", err)
	}
	raw, _ := yamlToJSON(data)
	e.log.Log("concierge_request", "id", id, "request", string(raw))
	return req, nil
}

// launch checks a launch_interactive_sandbox request and, if it passes,
// launches the sandbox.
func (e *conciergeExecutor) launch(ctx context.Context, id string, req conciergeRequest, resultPath string) conciergeResult {
	spec := req.Launch
	sreq := ConciergeSandboxRequest{
		Name: spec.Name, Harness: spec.Harness, Model: spec.Model,
		StaticMCPs: spec.StaticMCPs, DynamicMCPs: spec.DynamicMCPs,
		Workspaces: spec.Workspaces, Cwd: spec.Cwd, Replace: spec.Replace,
		Placement: spec.Placement, Schedulable: spec.Schedulable,
	}
	if e.d.runner == nil || e.d.runner.Launcher == nil {
		return conciergeResult{ID: id, Status: conciergeFailed, Detail: "terminal tabs need a runner"}
	}
	norm, err := e.d.validateConciergeRequest(sreq)
	if err != nil {
		e.log.Log("concierge_rejected", "id", id, "error", err.Error())
		return reject(id, "%v", err)
	}
	for i, w := range norm.Workspaces {
		real, err := e.checkWorkspace(w)
		if err != nil {
			e.log.Log("concierge_rejected", "id", id, "error", err.Error())
			return reject(id, "%v", err)
		}
		if norm.Cwd == w {
			norm.Cwd = real
		}
		norm.Workspaces[i] = real
	}
	var warnings []string
	if norm.DynamicMCPs != nil && *norm.DynamicMCPs && e.d.runner.MCPGatewayStatic {
		off := false
		norm.DynamicMCPs = &off
		warnings = append(warnings, "dynamic MCPs are disabled on this daemon; the sandbox has static MCPs only")
	}
	name := conciergeSandboxPrefix + norm.Name
	if err := e.checkSchedulableFlip(name, norm.Schedulable); err != nil {
		e.log.Log("concierge_rejected", "id", id, "error", err.Error())
		return reject(id, "%v", err)
	}
	if err := e.takeRate(); err != nil {
		e.log.Log("concierge_rejected", "id", id, "error", err.Error())
		return reject(id, "%v", err)
	}
	lifecycle.From(ctx).Mark("request_checked")

	_ = writeYAMLAtomic(resultPath, conciergeResult{ID: id, Status: conciergePending,
		Detail:  "launching " + name + "; the first launch can pull an image and wait for the MCP gateway",
		Sandbox: name, Warnings: []string{}, At: e.now().UTC()})
	e.log.Log("concierge_pending", "id", id, "sandbox", name)

	target, err := e.d.OpenConciergeSandbox(ctx, norm)
	res := conciergeResult{ID: id, Sandbox: name, Tab: target, Warnings: warnings}
	var already *terminal.AlreadyOpenError
	var conflict *runner.SandboxConflictError
	switch {
	case errors.As(err, &already):
		res.Status, res.Detail, res.Tab = conciergeAlreadyOpen, "tab "+name+" was already open and was focused", name
		e.log.Log("concierge_already_open", "id", id, "sandbox", name)
	case errors.As(err, &conflict) && conflict.ExistingAgent != "":
		res.Status = conciergeRejected
		res.Detail = fmt.Sprintf("sandbox %s exists running %s, not the requested harness's %s; nothing was removed. Pick another name, ask for the harness it was built with, or resend with replace: true after the user agrees to lose the sandbox's conversation history", name, conflict.ExistingAgent, conflict.WantedAgent)
		e.log.Log("concierge_rejected", "id", id, "error", res.Detail)
	case errors.As(err, &conflict):
		res.Status = conciergeRejected
		res.Detail = fmt.Sprintf("sandbox %s exists with different mounts; nothing was removed. existing: %v; requested: %v. Pick another name, or resend with replace: true after the user agrees to lose the sandbox's conversation history", name, conflict.Existing, conflict.Wanted)
		e.log.Log("concierge_rejected", "id", id, "error", res.Detail)
	case err != nil:
		res.Status, res.Detail, res.Tab = conciergeFailed, capString(err.Error()), ""
		e.log.Log("concierge_failed", "id", id, "error", err.Error())
	default:
		res.Status, res.Detail = conciergeOpened, "opened tab "+name
		p := terminal.Placement(norm.Placement)
		if p == terminal.PlacementDefault {
			p = e.d.ConciergePlacement()
		}
		if p != terminal.PlacementDefault {
			res.Detail = "opened " + name + " in a " + string(p)
		}
		if norm.Schedulable && !e.d.gatewayHasPostOffice(sanitizeSandboxName(name)) {
			res.Warnings = append(res.Warnings, "post-office is not on "+name+"'s gateway (is it in the catalog?): its agent cannot reach the concierge")
		}
		e.log.Log("concierge_opened", "id", id, "sandbox", name, "target", target)
	}
	return res
}

// checkSchedulableFlip refuses to turn schedulable on or off for a tracked
// sandbox whose terminal is open: the open tab would not pick the change up
// (docs/explanation/schedulable-sandboxes.md §5.4). With the tab closed the
// next open re-mints the gateway and adds or drops the prompt.
func (e *conciergeExecutor) checkSchedulableFlip(name string, schedulable bool) error {
	rec, err := e.d.interactiveRecord(name)
	if err != nil || rec.Schedulable == schedulable {
		return nil
	}
	if open, known := e.d.runner.InteractiveTabOpen(name); !known || !open {
		return nil
	}
	turn := "off"
	if schedulable {
		turn = "on"
	}
	return fmt.Errorf("%s's terminal is open; close it, then resend to turn schedulable %s", name, turn)
}

// deleteSandbox serves a delete_interactive_sandbox request the way the
// TUI's `d` on an exited agent does: DeleteInteractiveSession removes the
// sandbox and forgets the session. It refuses a session whose tab is open.
// On success choices.json is rewritten before the result, so it no longer
// lists the sandbox and its name is free for a launch at once.
func (e *conciergeExecutor) deleteSandbox(ctx context.Context, id string, req conciergeRequest) conciergeResult {
	turnDown := func(format string, args ...any) conciergeResult {
		res := reject(id, format, args...)
		e.log.Log("concierge_delete_rejected", "id", id, "name", req.Delete.Name, "error", res.Detail)
		return res
	}
	name := strings.TrimSpace(req.Delete.Name)
	if name == "" {
		return turnDown("spec.name is required: the sandbox's name from choices.json sandboxes")
	}
	if len(name) > conciergeMaxDeleteName {
		return turnDown("spec.name is longer than %d characters", conciergeMaxDeleteName)
	}
	if e.d.runner == nil {
		return conciergeResult{ID: id, Status: conciergeFailed, Detail: "interactive sessions need a runner"}
	}
	rec, err := e.d.interactiveRecord(name)
	if errors.Is(err, ErrInteractiveNotFound) && !strings.HasPrefix(name, conciergeSandboxPrefix) {
		if r, err2 := e.d.interactiveRecord(conciergeSandboxPrefix + name); err2 == nil {
			rec, err, name = r, nil, r.Name
		}
	}
	if err != nil {
		return turnDown("no interactive sandbox named %q is tracked; pick a name from choices.json sandboxes", name)
	}
	if err := e.takeDeleteRate(); err != nil {
		return turnDown("%v", err)
	}
	e.log.Log("concierge_delete_pending", "id", id, "name", name, "sandbox", rec.Sandbox)
	res := conciergeResult{ID: id, Sandbox: rec.Sandbox}
	err = e.d.DeleteInteractiveSession(ctx, name)
	switch {
	case errors.Is(err, ErrInteractiveRunning):
		return turnDown("%s's terminal is still open, so it was not deleted. Ask the user to close that tab or panel first, then send the delete again", name)
	case errors.Is(err, ErrInteractiveNotFound):
		return turnDown("no interactive sandbox named %q is tracked; pick a name from choices.json sandboxes", name)
	case err != nil:
		res.Status, res.Detail = conciergeFailed, capString(err.Error())
		e.log.Log("concierge_delete_failed", "id", id, "name", name, "sandbox", rec.Sandbox, "error", err.Error())
		return res
	}
	e.refreshChoices(ctx)
	res.Status, res.Detail = conciergeDeleted, "deleted sandbox "+rec.Sandbox+"; its name can be used again"
	e.log.Log("concierge_deleted", "id", id, "name", name, "sandbox", rec.Sandbox)
	return res
}

func capString(s string) string {
	if len(s) > conciergeMaxOutput {
		return s[:conciergeMaxOutput]
	}
	return s
}

// parseConciergeRequest decodes a request strictly (unknown fields rejected,
// in the spec too, against the op's own spec type).
func parseConciergeRequest(data []byte, fileID string) (conciergeRequest, error) {
	var req conciergeRequest
	if err := decodeStrict(data, &req); err != nil {
		return req, fmt.Errorf("invalid request: %v", err)
	}
	if req.Version != ConciergeRequestVersion {
		return req, fmt.Errorf("unsupported version %d (want %d)", req.Version, ConciergeRequestVersion)
	}
	if req.ID != fileID {
		return req, fmt.Errorf("id %q does not match the file name %q", req.ID, fileID)
	}
	var spec any
	switch req.Op {
	case opLaunchInteractiveSandbox:
		spec = &req.Launch
	case opDeleteInteractiveSandbox:
		spec = &req.Delete
	default:
		return req, fmt.Errorf("unknown op %q (allowed: %s, %s)", req.Op, opLaunchInteractiveSandbox, opDeleteInteractiveSandbox)
	}
	// yaml.Node.Decode cannot reject unknown fields, so the spec goes
	// through a strict decoder of its own.
	if req.Spec.Kind != 0 {
		raw, err := yaml.Marshal(&req.Spec)
		if err != nil {
			return req, fmt.Errorf("invalid request: spec: %v", err)
		}
		if err := decodeStrict(raw, spec); err != nil {
			return req, fmt.Errorf("invalid request: spec for %s: %v", req.Op, err)
		}
	}
	if len(req.Reason) > conciergeMaxReason {
		req.Reason = req.Reason[:conciergeMaxReason]
	}
	return req, nil
}

// decodeStrict decodes one YAML document into v, rejecting unknown fields.
func decodeStrict(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// checkWorkspace resolves symlinks and requires dir to be inside an allowed
// root and clear of the protected subtrees. It returns the resolved path.
func (e *conciergeExecutor) checkWorkspace(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("workspace %s: %v", dir, err)
	}
	if pathWithin(e.home, real) {
		return "", fmt.Errorf("workspace %s is or contains the home directory", dir)
	}
	for _, p := range e.protect {
		if pathWithin(real, p) || pathWithin(p, real) {
			return "", fmt.Errorf("workspace %s overlaps protected path %s", dir, p)
		}
	}
	roots := append([]string{}, e.cfg.DirRoots...)
	roots = append(roots, e.d.roots...)
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if pathWithin(real, rr) {
			return real, nil
		}
	}
	return "", fmt.Errorf("workspace %s is not inside an allowed directory root", dir)
}

// takeRate records one launch, or fails when the hourly limit is reached.
func (e *conciergeExecutor) takeRate() error {
	limit := e.cfg.MaxPerHour
	if limit <= 0 {
		limit = defaultConciergeLimit
	}
	return e.takeFrom(&e.launches, limit, "launches")
}

// takeDeleteRate records one delete, or fails when the hourly delete limit
// (separate from launches') is reached.
func (e *conciergeExecutor) takeDeleteRate() error {
	return e.takeFrom(&e.deletes, defaultConciergeDeleteLimit, "deletes")
}

func (e *conciergeExecutor) takeFrom(times *[]time.Time, limit int, what string) error {
	now := e.now()
	kept := (*times)[:0]
	for _, t := range *times {
		if now.Sub(t) < conciergeRateWindow {
			kept = append(kept, t)
		}
	}
	*times = kept
	if len(kept) >= limit {
		return fmt.Errorf("rate limit: at most %d %s per hour", limit, what)
	}
	*times = append(*times, now)
	return nil
}

// SetConciergePlacement sets where concierge launches open their terminal
// when a request names no placement: terminal.PlacementTab, PlacementPanel,
// or PlacementDefault for the terminal's own default (a panel in Rex, a tab
// elsewhere). It fails when the concierge is not enabled or p is not a
// placement. The new default reaches info/choices.json on the executor's next
// pass.
func (d *Daemon) SetConciergePlacement(p terminal.Placement) error {
	c := d.concierge
	if c == nil {
		return ErrConciergeUnavailable
	}
	p, err := terminal.ParsePlacement(string(p))
	if err != nil {
		return err
	}
	c.mu.Lock()
	prev := c.placement
	c.placement = p
	c.mu.Unlock()
	if prev != p {
		d.audit.Log("concierge_placement", "placement", placementName(p))
	}
	return nil
}

// ConciergePlacement is the default placement of concierge launches
// (SetConciergePlacement); "" when unset or the concierge is not enabled.
func (d *Daemon) ConciergePlacement() terminal.Placement {
	c := d.concierge
	if c == nil {
		return terminal.PlacementDefault
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.placement
}

// placementName is p for audit and result details, "default" when empty.
func placementName(p terminal.Placement) string {
	if p == terminal.PlacementDefault {
		return "default"
	}
	return string(p)
}

// --- choices.json (§5.1) ---

type conciergeChoices struct {
	Version     int                    `json:"version"`
	GeneratedAt time.Time              `json:"generated_at"`
	Harnesses   []conciergeHarnessInfo `json:"harnesses"`
	Models      struct {
		Default  string               `json:"default"`
		Options  []conciergeModelInfo `json:"options"`
		FreeForm bool                 `json:"free_form"`
	} `json:"models"`
	MCP struct {
		GatewayConfigured bool     `json:"gateway_configured"`
		DefaultStatic     []string `json:"default_static"`
		SessionStatic     []string `json:"session_static"`
		DynamicDefault    bool     `json:"dynamic_default"`
		DynamicAllowed    bool     `json:"dynamic_allowed"`
		KnownServers      []string `json:"known_servers"`
	} `json:"mcp"`
	Directories struct {
		Roots      []string           `json:"roots"`
		Candidates []conciergeDirInfo `json:"candidates"`
	} `json:"directories"`
	Placement struct {
		// Default is what a request without spec.placement gets: "tab",
		// "panel", or "" for the terminal's own default.
		Default     string   `json:"default"`
		Options     []string `json:"options"`
		Description string   `json:"description"`
	} `json:"placement"`
	Limits struct {
		MaxWorkspaces int `json:"max_workspaces"`
		NameMax       int `json:"name_max"`
	} `json:"limits"`
	// Schedulable says whether spec.schedulable can be used
	// (docs/explanation/schedulable-sandboxes.md §5.2).
	Schedulable conciergeSchedulableInfo `json:"schedulable"`
	// Sandboxes are the interactive sandboxes that still exist, of every
	// kind (the TUI can delete any of them).
	Sandboxes []conciergeSandboxInfo `json:"sandboxes"`
}

// conciergeSchedulableInfo is choices.json's schedulable: Available is false,
// with Note giving the reason, when no MCP gateway is configured.
type conciergeSchedulableInfo struct {
	Available bool   `json:"available"`
	Harness   string `json:"harness"`
	Note      string `json:"note"`
}

// conciergeSchedulableNote is choices.json's schedulable.note when available.
const conciergeSchedulableNote = "spec.schedulable: true adds post-office and lets the sandbox's agent propose a scheduled project to you"

// conciergeSandboxInfo is one interactive session (InteractiveSession) whose
// sandbox still exists. Status is "running" while its terminal is open and
// "exited" once it has closed.
type conciergeSandboxInfo struct {
	Name       string   `json:"name"`
	Sandbox    string   `json:"sandbox"`
	Kind       string   `json:"kind"`
	Status     string   `json:"status"`
	WorkStream string   `json:"work_stream,omitempty"`
	Task       string   `json:"task,omitempty"`
	Harness    string   `json:"harness"`
	Model      string   `json:"model"`
	Mounts     []string `json:"mounts"`
	Cwd        string   `json:"cwd"`
	// Schedulable: launched with spec.schedulable, so its agent may send
	// the concierge a scheduled-project proposal.
	Schedulable bool `json:"schedulable"`
}

// conciergePlacementNote is choices.json's placement.description.
const conciergePlacementNote = `where the sandbox's terminal opens: "tab" for a new tab (a window in Rex), "panel" for a panel to the right of the user's orch pane (terminals that cannot split, such as Ghostty, open a tab). Omit spec.placement for placement.default; "" there is the terminal's own default: a panel in Rex, a tab elsewhere`

// conciergeHarnessInfo is one harness a sandbox can be built from. Models,
// when set, says what `model` means for it where models.options (claude's
// aliases) does not apply.
type conciergeHarnessInfo struct {
	Name        string `json:"name"`
	Default     bool   `json:"default"`
	Kit         string `json:"kit,omitempty"`
	Image       string `json:"image,omitempty"`
	Description string `json:"description"`
	Models      string `json:"models,omitempty"`
}

// conciergeCodexModels is the codex harness's Models note.
const conciergeCodexModels = "models.options are claude's and do not apply: give a model id the LLM gateway serves to Codex (passed as `codex --model`), or default for codex-acp-client's own"

type conciergeModelInfo struct {
	Name       string `json:"name"`
	ResolvesTo string `json:"resolves_to"`
}

type conciergeDirInfo struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

const conciergeMaxCandidates = 200

// Choices describes what a concierge sandbox can be built from, and which
// interactive sandboxes already exist.
func (d *Daemon) Choices(ctx context.Context) conciergeChoices {
	var c conciergeChoices
	c.Version = 1
	c.GeneratedAt = time.Now().UTC()
	r := d.runner
	if r != nil {
		h, ok := r.DefaultHarness()
		if ok {
			c.Harnesses = append(c.Harnesses, conciergeHarnessInfo{
				Name: h.Name, Default: true, Kit: h.Kit, Image: h.Image,
				Description: "claude code in the ACP sandbox image",
			})
		}
		if h, err := r.Harness(task.HarnessCodex); err == nil {
			c.Harnesses = append(c.Harnesses, conciergeHarnessInfo{
				Name: h.Name, Image: h.Image,
				Description: "OpenAI Codex in the codex-acp sandbox image",
				Models:      conciergeCodexModels,
			})
		}
		c.MCP.GatewayConfigured = true
		c.MCP.DefaultStatic = nonNil(r.MCPGatewayServers)
		c.MCP.SessionStatic = nonNil(r.SessionMCPServers)
		c.MCP.DynamicDefault = !r.MCPGatewayStatic
		c.MCP.DynamicAllowed = !r.MCPGatewayStatic
		c.MCP.KnownServers = nonNil(append(append([]string{}, r.MCPGatewayServers...), r.SessionMCPServers...))
	}
	c.Models.Default = task.ModelDefault
	c.Models.FreeForm = true
	c.Models.Options = []conciergeModelInfo{{Name: task.ModelDefault, ResolvesTo: "claude's own default"}}
	for _, kv := range sbx.ClaudeEnv {
		k, v, _ := strings.Cut(kv, "=")
		if alias, ok := strings.CutPrefix(k, "ANTHROPIC_DEFAULT_"); ok && strings.HasSuffix(alias, "_MODEL") {
			alias = strings.ToLower(strings.TrimSuffix(alias, "_MODEL"))
			c.Models.Options = append(c.Models.Options, conciergeModelInfo{Name: alias, ResolvesTo: v})
		}
	}
	c.Placement.Default = string(d.ConciergePlacement())
	c.Placement.Options = []string{string(terminal.PlacementTab), string(terminal.PlacementPanel)}
	c.Placement.Description = conciergePlacementNote
	c.Limits.MaxWorkspaces = conciergeMaxWorkspaces
	c.Limits.NameMax = 41
	c.Directories.Roots = []string{}
	c.Directories.Candidates = []conciergeDirInfo{}
	if d.concierge != nil {
		for _, root := range d.concierge.cfg.DirRoots {
			c.Directories.Roots = append(c.Directories.Roots, root)
			c.Directories.Candidates = append(c.Directories.Candidates, gitChildren(root)...)
		}
	}
	c.Schedulable = conciergeSchedulableInfo{Harness: task.HarnessDefault, Note: schedulableGatewayNote}
	if r != nil && strings.TrimSpace(r.MCPGatewayURL) != "" {
		c.Schedulable.Available, c.Schedulable.Note = true, conciergeSchedulableNote
	}
	c.Sandboxes = []conciergeSandboxInfo{}
	for _, s := range d.existingInteractiveSessions(ctx) {
		c.Sandboxes = append(c.Sandboxes, conciergeSandboxInfo{
			Name: s.Name, Sandbox: s.Sandbox, Kind: s.Kind, Status: string(s.Status),
			WorkStream: s.WorkStream, Task: s.Task, Harness: s.Harness, Model: s.Model,
			Mounts: nonNil(s.Mounts), Cwd: s.Cwd, Schedulable: s.Schedulable,
		})
	}
	return c
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// gitChildren lists the immediate children of root that contain .git, in
// name order and capped.
func gitChildren(root string) []conciergeDirInfo {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []conciergeDirInfo
	for _, ent := range entries {
		if len(out) >= conciergeMaxCandidates {
			break
		}
		p := filepath.Join(root, ent.Name())
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(p, ".git")); err == nil {
			out = append(out, conciergeDirInfo{Path: p, Kind: "git", Source: "root"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// refreshChoices rewrites info/choices.json atomically when its content
// (ignoring the timestamp) changed. It runs on every executor poll
// (defaultConciergePoll), so a terminal opening or closing shows within a
// poll and a removed sandbox within a poll plus the `sbx ls` cache TTL.
func (e *conciergeExecutor) refreshChoices(ctx context.Context) {
	c := e.d.Choices(ctx)
	c.GeneratedAt = time.Time{}
	probe, err := json.Marshal(c)
	if err != nil {
		return
	}
	sum := sha256.Sum256(probe)
	if sum == e.lastHash {
		return
	}
	c.GeneratedAt = e.now().UTC()
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(e.info(), 0o755); err != nil {
		e.log.Log("concierge_exec_error", "err", err.Error())
		return
	}
	path := filepath.Join(e.info(), conciergeChoicesFile)
	tmp, err := os.CreateTemp(e.info(), ".choices.*")
	if err != nil {
		e.log.Log("concierge_exec_error", "err", err.Error())
		return
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		return
	}
	_ = os.Chmod(tmp.Name(), 0o644)
	if err := os.Rename(tmp.Name(), path); err != nil {
		e.log.Log("concierge_exec_error", "err", err.Error())
		return
	}
	e.lastHash = sum
}
