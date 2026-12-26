package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/slimslenderslacks/work/internal/prompts"
)

// PromptsConfig is the daemon's prompt override setup: orch daemon's
// --prompts-dir layers, WORKINGMAN_PROMPTS_DIR and --prompts-strict
// (docs/proposals/agent-extensibility.md X.1, X.3).
type PromptsConfig struct {
	// Dirs are the host prompt directories, highest priority first. The
	// embedded defaults sit below them. Empty means the defaults alone.
	Dirs []string
	// Strict fails New when an override layer is bad at startup, and a launch
	// while the prompt set does not build, instead of falling back to the
	// last good set.
	Strict bool
	// HistoryDir is the prompt history root each new template_version is
	// stored under (prompts.DefaultHistoryRoot for orch daemon). Empty
	// records no history.
	HistoryDir string
}

// promptsDebounce is how long the prompt-dir watch waits after an event
// before it rebuilds, so an editor's write-rename burst is one rebuild.
const promptsDebounce = 200 * time.Millisecond

// promptsState is the daemon's prompt store and its notification state.
type promptsState struct {
	cfg   *PromptsConfig
	store *prompts.Store
	dirs  []string // cfg.Dirs, absolute

	// custom caches promptVersionCustom by version.
	custom sync.Map // short version -> bool

	mu sync.Mutex
	// running is set once Run flushes pending; before that a report is
	// queued, so a bad layer at startup is notified once post-office and the
	// test sinks are wired.
	running bool
	pending []prompts.InvalidSet
}

// WithPrompts makes the daemon build its own prompt store over cfg's layers
// and hand it to the runner (Runner.Prompts). Without it launches render the
// embedded defaults.
func WithPrompts(cfg PromptsConfig) Option {
	return func(d *Daemon) { d.prompts.cfg = &cfg }
}

// PromptStore is the store launches render from: the daemon's own, or the
// embedded defaults when WithPrompts was not given.
func (d *Daemon) PromptStore() *prompts.Store {
	if d.prompts.store != nil {
		return d.prompts.store
	}
	return prompts.DefaultStore()
}

// resolvePrompts builds the prompt store of WithPrompts, hands it and its
// dirs to the runner, and logs the active layers. A prompt dir may not
// overlap a watched root: control dirs are mounted into planning, wolf and
// workingman sandboxes (X.8). With Strict a bad layer fails it.
func (d *Daemon) resolvePrompts() error {
	cfg := d.prompts.cfg
	if cfg == nil {
		return nil
	}
	dirs := make([]string, 0, len(cfg.Dirs))
	layers := make([]prompts.Layer, 0, len(cfg.Dirs)+1)
	for _, dir := range cfg.Dirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("prompts dir %q: %w", dir, err)
		}
		for _, r := range d.roots {
			rabs, err := filepath.Abs(r)
			if err != nil {
				continue
			}
			if within(abs, rabs) || within(rabs, abs) {
				return fmt.Errorf("prompts dir %s overlaps watched root %s: control dirs are mounted into sandboxes, and prompt dirs never may be; pick a dir outside every --root", abs, rabs)
			}
		}
		dirs = append(dirs, abs)
		layers = append(layers, prompts.DirLayer(abs))
	}
	layers = append(layers, prompts.EmbeddedLayer())
	var history *prompts.History
	if cfg.HistoryDir != "" {
		history = prompts.NewHistory(cfg.HistoryDir)
	}
	store, err := prompts.NewStoreWithOptions(prompts.Options{
		Logf:      d.promptsLogf,
		Strict:    cfg.Strict,
		OnInvalid: d.promptSetInvalid,
		History:   history,
	}, layers...)
	if err != nil {
		return fmt.Errorf("prompts: %w", err)
	}
	d.prompts.store = store
	d.prompts.dirs = dirs
	if d.runner != nil {
		d.runner.Prompts = store
		d.runner.PromptDirs = append([]string(nil), dirs...)
	}
	d.logPromptLayers()
	return nil
}

// logPromptLayers logs prompts_config, the active override layers and the
// templates they override, and one prompts_layer per layer.
func (d *Daemon) logPromptLayers() {
	var overridden, partials []string
	seen := map[string]bool{}
	for _, dir := range d.prompts.dirs {
		tmpls, parts := promptDirFiles(dir)
		_, statErr := os.Stat(dir)
		d.audit.Log("prompts_layer",
			"dir", dir,
			"exists", strconv.FormatBool(statErr == nil),
			"templates", strings.Join(tmpls, ","),
			"partials", strings.Join(parts, ","),
		)
		for _, t := range tmpls {
			if !seen[t] {
				seen[t] = true
				overridden = append(overridden, t)
			}
		}
		for _, p := range parts {
			if !seen[p] {
				seen[p] = true
				partials = append(partials, p)
			}
		}
	}
	sort.Strings(overridden)
	sort.Strings(partials)
	layers := append(append([]string(nil), d.prompts.dirs...), "embedded@"+prompts.OrchVersion)
	d.audit.Log("prompts_config",
		"layers", strings.Join(layers, ","),
		"strict", strconv.FormatBool(d.prompts.cfg.Strict),
		"overridden", strings.Join(overridden, ","),
		"partials", strings.Join(partials, ","),
	)
}

// promptDirFiles lists a prompt dir's top-level templates and partials.
func promptDirFiles(dir string) (tmpls, partials []string) {
	fsys := os.DirFS(dir)
	tmpls, _ = fs.Glob(fsys, "*.tmpl")
	partials, _ = fs.Glob(fsys, "partials/*.tmpl")
	sort.Strings(tmpls)
	sort.Strings(partials)
	return tmpls, partials
}

// promptsLogf is the store's Logf. Its prompt_set_invalid line is left to
// promptSetInvalid, which audits it with fields; the warnings go to the
// audit log as they are.
func (d *Daemon) promptsLogf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	event, detail, _ := strings.Cut(line, " ")
	switch event {
	case "prompt_set_invalid":
		return
	case "prompt_contract_warning", "prompt_set_warning", "prompt_history_stored", "prompt_history_error":
		d.audit.Log(event, "detail", detail)
	default:
		d.audit.Log("prompts_log", "detail", line)
	}
}

// promptSetInvalid is the store's OnInvalid hook, called with the store's
// lock held: it audits prompt_set_invalid and notifies the operator, or
// queues the notification until Run starts.
func (d *Daemon) promptSetInvalid(ev prompts.InvalidSet) {
	kv := []string{"fingerprint", prompts.ShortVersion(ev.Fingerprint), "file", ev.File, "error", ev.Err.Error(),
		"startup", strconv.FormatBool(ev.Startup), "outcome", d.promptInvalidOutcome(ev)}
	d.audit.Log("prompt_set_invalid", kv...)
	d.prompts.mu.Lock()
	if !d.prompts.running {
		d.prompts.pending = append(d.prompts.pending, ev)
		d.prompts.mu.Unlock()
		return
	}
	d.prompts.mu.Unlock()
	d.notifyPromptSetInvalid(ev)
}

// promptInvalidOutcome says what the daemon does about a bad set.
func (d *Daemon) promptInvalidOutcome(ev prompts.InvalidSet) string {
	switch {
	case d.prompts.cfg != nil && d.prompts.cfg.Strict:
		return "strict: launches fail until the prompt set is fixed"
	case ev.Startup:
		return "running on the embedded defaults only"
	default:
		return "launches keep using the last good prompt set"
	}
}

// notifyPromptSetInvalid sends the operator one post-office notification per
// bad fingerprint (per error, when the inputs could not be read); the
// problem-notification dedupe holds it to one per daemon run.
func (d *Daemon) notifyPromptSetInvalid(ev prompts.InvalidSet) {
	reason := "prompt_set_invalid:" + ev.Fingerprint
	if ev.Fingerprint == "" {
		reason = "prompt_set_invalid:read:" + ev.Err.Error()
	}
	what := "the prompt set"
	if ev.File != "" {
		what = ev.File
	}
	body := fmt.Sprintf("A prompt override failed validation.\n\nFile: %s\nError: %v\n", what, ev.Err)
	if ev.Fingerprint != "" {
		body += "Fingerprint: " + prompts.ShortVersion(ev.Fingerprint) + "\n"
	}
	body += "\nThe daemon is " + d.promptInvalidOutcome(ev) + ". Fix the file (`orch prompts check` validates it offline); the next save is picked up without a restart."
	d.notifyProblem("", reason, "Prompt override invalid: "+what, body)
}

// beginPrompts flushes the notifications queued before Run and watches the
// prompt dirs so that a bad edit is reported when the file is saved, not at
// the next launch.
func (d *Daemon) beginPrompts(ctx context.Context) {
	if d.prompts.store == nil {
		return
	}
	d.prompts.mu.Lock()
	d.prompts.running = true
	pending := d.prompts.pending
	d.prompts.pending = nil
	d.prompts.mu.Unlock()
	for _, ev := range pending {
		d.notifyPromptSetInvalid(ev)
	}
	if len(d.prompts.dirs) == 0 {
		return
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		d.audit.Log("prompts_watch_error", "err", err.Error())
		return
	}
	for _, dir := range d.prompts.dirs {
		addPromptWatch(w, dir)
	}
	go d.watchPrompts(ctx, w)
}

// addPromptWatch watches dir and its partials/, when they exist. A missing
// dir is caught by the store's stat pass at the next launch instead.
func addPromptWatch(w *fsnotify.Watcher, dir string) {
	_ = w.Add(dir)
	_ = w.Add(filepath.Join(dir, "partials"))
}

// watchPrompts rebuilds the store, debounced, on any event under the prompt
// dirs, until ctx is done. The rebuild is the store's stat pass, which also
// reports a bad set through OnInvalid.
func (d *Daemon) watchPrompts(ctx context.Context, w *fsnotify.Watcher) {
	defer w.Close()
	var timer *time.Timer
	var fire <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if ev.Has(fsnotify.Create) && filepath.Base(ev.Name) == "partials" {
				_ = w.Add(ev.Name)
			}
			if timer == nil {
				timer = time.NewTimer(promptsDebounce)
			} else {
				timer.Reset(promptsDebounce)
			}
			fire = timer.C
		case <-fire:
			fire = nil
			// Config runs the stat pass, rebuilding when an input changed.
			d.prompts.store.Config()
			d.pokePromptReload()
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			d.audit.Log("prompts_watch_error", "err", err.Error())
		}
	}
}
