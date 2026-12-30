package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// Mid-session prompt reload (docs/proposals/agent-extensibility.md X.3).
//
// Every launch renders the current prompt. This file is for the sessions
// that outlive a prompt change: the persistent kinds (persistentPromptKinds,
// session_prompt.go). Each kind has a reload policy, its profile's Reload
// unless prompts.yaml's reload: sets one:
//
//   - next-launch: nothing until the next launch. Every ephemeral kind has
//     it, whatever prompts.yaml says: their instructions.md is never
//     rewritten under a live session.
//   - notify: re-render with the Data the session launched with (kept in its
//     sessionEntry, runner.SessionPrompt.Data), rewrite .orch/instructions.md
//     atomically, and queue the reload turn through session prompt delivery
//     (sessionPrompter.reload), which never interrupts a turn. Step-Up and
//     the workingman agent get no extra turn: the turns the daemon gives them
//     carry the version instead (StepUpPromptFor, workingmanNudgePreamble).
//   - restart: close the session at its next idle point (the same queue) and
//     launch it again. The supervisor relaunches the workingman and Step-Up
//     agents; the daemon summons the concierge, or opens sleepy-head if a
//     schedule is still behind.
//   - pin: never change the prompt under the session.
//
// The check runs when the prompt-dir watch has rebuilt the store and every
// promptReloadPoll. A version is what was sent, not what the agent
// confirmed: the session's prompt (session.json's prompt_version, the
// snapshot) is updated when the file is rewritten. A session adopted after a
// restart whose Data could not be rebuilt (reconciledPromptData), an adopted
// session under restart (this daemon cannot close it), and a kind that needs
// the reload turn while session prompt delivery is off, fall back to
// next-launch and log prompt_reload_skipped once per version.
//
// Audit: prompt_reloaded session= from= to= policy= kind=;
// prompt_reload_skipped and prompt_reload_error with the same fields plus
// reason= or err=; and, from the delivery, prompt_reload_sent,
// prompt_reload_dropped and prompt_reload_error target=.

const (
	// defaultPromptReloadPoll is how often the live sessions are checked
	// without a prompt-dir event.
	defaultPromptReloadPoll = 30 * time.Second
	// promptReloadEvent is the delivery's audit prefix.
	promptReloadEvent = "prompt_reload"
	// promptRestartWait bounds how long a restarted concierge or sleepy-head
	// may take to end before it is launched again.
	promptRestartWait = 2 * time.Minute
)

// reloadPolicy is kind's policy under cfg: prompts.yaml's, else the
// default, its profile's Reload (next-launch when empty). An ephemeral kind
// always has next-launch.
func reloadPolicy(cfg prompts.Config, kind agent.Kind) prompts.ReloadPolicy {
	if !persistentPromptKinds[kind.String()] {
		return prompts.ReloadNextLaunch
	}
	if p, ok := cfg.ReloadPolicy(kind.String()); ok {
		return p
	}
	if p := kind.Profile().Reload; p != "" {
		return prompts.ReloadPolicy(p)
	}
	return prompts.ReloadNextLaunch
}

// reloadNeedsTurn reports whether a notify reload of kind queues the reload
// turn: not for the kinds whose daemon-given turns carry the version.
func reloadNeedsTurn(kind agent.Kind) bool {
	return kind != agent.StepUpAgent && kind != agent.WorkingmanAgent && kind != agent.GithubIssueAgent
}

// promptVersionLine is the versioned pointer the daemon's turns into Step-Up
// and the workingman agent start with.
func promptVersionLine(version string) string {
	return fmt.Sprintf("Read .orch/instructions.md (version %s) if you have not read that version in this conversation.", version)
}

// promptReloadText is the reload turn.
func promptReloadText(from, to string) string {
	return fmt.Sprintf("Your instructions changed (prompt version %s → %s). Re-read .orch/instructions.md and follow the new version from now on.", from, to)
}

// promptReloadState is the reload checker's state.
type promptReloadState struct {
	// poll overrides defaultPromptReloadPoll (test seam; <= 0 means the
	// default).
	poll time.Duration

	// apply serialises applying policies: the checker's pass and an
	// operator's `orch prompts reload` (ReloadPrompts).
	apply sync.Mutex

	mu   sync.Mutex
	wake chan struct{} // nil until beginPromptReload
	// notes holds per-launch bookkeeping, by reloadNoteKey.
	notes map[string]*reloadNote
}

// reloadNote is what the checker remembers of one launch.
type reloadNote struct {
	// told is the version the agent was last told about: its launch
	// version, then each reload turn's; set once a reload turn is queued.
	told string
	// noted is the version a skip or an error was last handled for, so
	// each is handled once.
	noted string
	// restart is set once a restart is queued for the launch: it ends at
	// the next idle point, so one is enough whatever the version.
	restart bool
}

// The outcomes of applying a policy to one session (PromptReload.Outcome).
const (
	// reloadReloaded: instructions.md was rewritten with the new version
	// (and the reload turn queued, for the kinds that take one).
	reloadReloaded = "reloaded"
	// reloadRestartQueued: the session closes at its next idle point and
	// is launched again.
	reloadRestartQueued = "restart_queued"
	// reloadUpToDate: the session was sent the current version already.
	reloadUpToDate = "up_to_date"
	// reloadSkipped: nothing done until the next launch; Reason says why.
	reloadSkipped = "skipped"
	// reloadError: the reload failed; Reason is the error.
	reloadError = "error"
)

// reloadResult is what applying a policy to one session did.
type reloadResult struct {
	outcome string
	reason  string
	// to is the version the session is on, or will be, after it.
	to string
}

// reloadNoteKey identifies one launch: a relaunch may reuse the session id.
func reloadNoteKey(id string, startedAt time.Time) string {
	return id + "@" + strconv.FormatInt(startedAt.UnixNano(), 10)
}

// pokePromptReload wakes the checker, if it runs.
func (d *Daemon) pokePromptReload() {
	d.promptReload.mu.Lock()
	c := d.promptReload.wake
	d.promptReload.mu.Unlock()
	if c != nil {
		poke(c)
	}
}

// beginPromptReload starts the checker from Run.
func (d *Daemon) beginPromptReload(ctx context.Context) {
	if d.runner == nil {
		return
	}
	r := &d.promptReload
	wake := make(chan struct{}, 1)
	r.mu.Lock()
	r.wake = wake
	r.notes = map[string]*reloadNote{}
	r.mu.Unlock()
	if !d.beginHandler() {
		return
	}
	go func() {
		defer d.handlers.Done()
		tick := time.NewTicker(orDefaultDuration(r.poll, defaultPromptReloadPoll))
		defer tick.Stop()
		for {
			d.checkPromptReloads()
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-tick.C:
			}
		}
	}()
}

// trackedPrompt is one live persistent session, as the checker sees it.
type trackedPrompt struct {
	key  string
	note string // reloadNoteKey
	id   string
	e    sessionEntry
}

// checkPromptReloads applies each live persistent session's policy whose
// kind's prompt version is no longer the one it was sent.
func (d *Daemon) checkPromptReloads() {
	d.promptReload.apply.Lock()
	defer d.promptReload.apply.Unlock()
	store := d.PromptStore()
	live := d.trackedPrompts(func(e sessionEntry) bool { return persistentPromptKinds[e.kind.String()] })

	present := map[string]bool{}
	var cfg prompts.Config
	if len(live) > 0 {
		cfg = store.Config()
	}
	for _, t := range live {
		present[t.note] = true
		from := t.e.config.Prompt.Version
		v, err := store.Version(t.e.kind)
		if from == "" || err != nil {
			continue // launched before versions were recorded, or no template
		}
		if to := prompts.ShortVersion(v); to != from {
			d.applyPromptReload(store, t, reloadPolicy(cfg, t.e.kind), from, to)
		}
	}
	r := &d.promptReload
	r.mu.Lock()
	for k := range r.notes {
		if !present[k] {
			delete(r.notes, k)
		}
	}
	r.mu.Unlock()
}

// trackedPrompts lists the live sessions keep admits.
func (d *Daemon) trackedPrompts(keep func(sessionEntry) bool) []trackedPrompt {
	var live []trackedPrompt
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for key, e := range d.sessions {
		if e.sess == nil || !keep(e) {
			continue
		}
		id := e.sess.Name()
		live = append(live, trackedPrompt{key: key, note: reloadNoteKey(id, e.startedAt), id: id, e: e})
	}
	return live
}

// note returns t's bookkeeping, creating it.
func (r *promptReloadState) note(key string) *reloadNote {
	if r.notes == nil {
		r.notes = map[string]*reloadNote{} // a forced reload before the checker starts
	}
	n := r.notes[key]
	if n == nil {
		n = &reloadNote{}
		r.notes[key] = n
	}
	return n
}

// reloadOnce reports whether to has not been handled for t yet, and marks it.
func (d *Daemon) reloadOnce(t trackedPrompt, to string) bool {
	r := &d.promptReload
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.note(t.note)
	if n.noted == to {
		return false
	}
	n.noted = to
	return true
}

func reloadFields(t trackedPrompt, from, to string, policy prompts.ReloadPolicy, kv ...string) []string {
	return append([]string{"session", t.id, "kind", t.e.kind.String(), "from", from, "to", to, "policy", string(policy)}, kv...)
}

// skipPromptReload falls back to next-launch for t, logging why once.
func (d *Daemon) skipPromptReload(t trackedPrompt, from, to string, policy prompts.ReloadPolicy, reason string) reloadResult {
	if d.reloadOnce(t, to) {
		d.audit.Log("prompt_reload_skipped", reloadFields(t, from, to, policy, "reason", reason)...)
	}
	return reloadResult{outcome: reloadSkipped, reason: reason, to: from}
}

// reloadFailed is a reload of t that failed with err, logged once per
// version.
func (d *Daemon) reloadFailed(t trackedPrompt, from, to string, policy prompts.ReloadPolicy, err error) reloadResult {
	if d.reloadOnce(t, to) {
		d.audit.Log("prompt_reload_error", reloadFields(t, from, to, policy, "err", err.Error())...)
	}
	return reloadResult{outcome: reloadError, reason: err.Error(), to: from}
}

// applyPromptReload applies policy to t, whose prompt moved from from to to
// (the same version for an operator's forced restart).
func (d *Daemon) applyPromptReload(store *prompts.Store, t trackedPrompt, policy prompts.ReloadPolicy, from, to string) reloadResult {
	p := d.sessionPrompts.p
	switch policy {
	case prompts.ReloadNotify:
		if t.e.config.Prompt.Data == nil {
			return d.skipPromptReload(t, from, to, policy, "launch data unknown")
		}
		if reloadNeedsTurn(t.e.kind) && p == nil {
			return d.skipPromptReload(t, from, to, policy, "no session prompt delivery")
		}
		return d.notifyPromptReload(store, t, from)
	case prompts.ReloadRestart:
		if _, adopted := t.e.sess.(*reconciledSession); adopted {
			return d.skipPromptReload(t, from, to, policy, "adopted session cannot be closed")
		}
		if p == nil {
			return d.skipPromptReload(t, from, to, policy, "no session prompt delivery")
		}
		res := reloadResult{outcome: reloadRestartQueued, to: to}
		r := &d.promptReload
		r.mu.Lock()
		n := r.note(t.note)
		queued := n.restart
		n.restart = true
		r.mu.Unlock()
		if !queued {
			p.reload(t.id, sessionNudge{event: promptReloadEvent, atIdle: func() { d.restartForPrompt(t, from, to) }})
		}
		return res
	case prompts.ReloadPin:
		// The policy doing its job, not a fallback: nothing is logged.
		return reloadResult{outcome: reloadSkipped, reason: "pinned: the next launch gets the new version", to: from}
	}
	return reloadResult{outcome: reloadSkipped, reason: "next-launch: the next launch gets the new version", to: from}
}

// notifyPromptReload is the notify policy: re-render, rewrite, record, and
// queue the reload turn where the kind takes one.
func (d *Daemon) notifyPromptReload(store *prompts.Store, t trackedPrompt, from string) reloadResult {
	rendered, err := store.Render(t.e.kind, *t.e.config.Prompt.Data)
	if err != nil {
		to, _ := store.Version(t.e.kind)
		return d.reloadFailed(t, from, prompts.ShortVersion(to), prompts.ReloadNotify, err)
	}
	to := rendered.ShortVersion()
	if to == from {
		return reloadResult{outcome: reloadUpToDate, to: to}
	}
	path := filepath.Join(t.e.config.Prompt.Data.Workspace, ".orch", "instructions.md")
	if err := writeFileAtomic(path, []byte(rendered.Text)); err != nil {
		return d.reloadFailed(t, from, to, prompts.ReloadNotify, err)
	}
	sp := runner.NewSessionPrompt(rendered)
	sp.Data = t.e.config.Prompt.Data
	if !d.setSessionPrompt(t.key, t.id, t.e.startedAt, sp) {
		return reloadResult{outcome: reloadSkipped, reason: "session ended", to: from}
	}
	if root := d.sessionsRootOrEmpty(); root != "" {
		if err := (session.Store{Root: root}).SetPromptVersion(t.id, to); err != nil {
			d.audit.Log("prompt_reload_error", reloadFields(t, from, to, prompts.ReloadNotify, "err", err.Error())...)
		}
	}
	d.audit.Log("prompt_reloaded", reloadFields(t, from, to, prompts.ReloadNotify)...)
	d.markSnapshotDirty()
	res := reloadResult{outcome: reloadReloaded, to: to}
	if !reloadNeedsTurn(t.e.kind) {
		return res
	}
	r := &d.promptReload
	r.mu.Lock()
	if n := r.note(t.note); n.told == "" {
		n.told = from
	}
	r.mu.Unlock()
	d.sessionPrompts.p.reload(t.id, sessionNudge{
		event: promptReloadEvent,
		text:  func() (string, bool) { return d.promptReloadTurn(t) },
		meta:  map[string]any{acpclient.MetaSender: "orch daemon", acpclient.MetaInjected: true},
	})
	return res
}

// promptReloadTurn is the reload turn's text at send time: from the version
// the agent was last told about to the one it has now. false means the two
// are the same again, or the session is gone.
func (d *Daemon) promptReloadTurn(t trackedPrompt) (string, bool) {
	d.sessionsMu.Lock()
	e, ok := d.sessions[t.key]
	d.sessionsMu.Unlock()
	if !ok || e.sess.Name() != t.id || !e.startedAt.Equal(t.e.startedAt) {
		return "", false
	}
	cur := e.config.Prompt.Version
	r := &d.promptReload
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.note(t.note)
	if cur == "" || cur == n.told {
		return "", false
	}
	text := promptReloadText(n.told, cur)
	n.told = cur
	return text, true
}

// setSessionPrompt records sp as the prompt of the session tracked under key,
// if it is still the launch with this id and start. It reports whether it
// was.
func (d *Daemon) setSessionPrompt(key, id string, startedAt time.Time, sp runner.SessionPrompt) bool {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	e, ok := d.sessions[key]
	if !ok || e.sess == nil || e.sess.Name() != id || !e.startedAt.Equal(startedAt) {
		return false
	}
	e.config.Prompt = sp
	d.sessions[key] = e
	return true
}

// sessionPromptVersion is the prompt version the session tracked under key
// was last sent; "" when none is tracked.
func (d *Daemon) sessionPromptVersion(key string) string {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	return d.sessions[key].config.Prompt.Version
}

// restartForPrompt is the restart policy at the session's idle point: close
// it, and launch it again.
func (d *Daemon) restartForPrompt(t trackedPrompt, from, to string) {
	d.sessionsMu.Lock()
	e, ok := d.sessions[t.key]
	d.sessionsMu.Unlock()
	if !ok || e.sess.Name() != t.id || !e.startedAt.Equal(t.e.startedAt) {
		return
	}
	d.audit.Log("prompt_reloaded", reloadFields(t, from, to, prompts.ReloadRestart)...)
	if err := e.sess.Close(); err != nil {
		d.audit.Log("prompt_reload_error", reloadFields(t, from, to, prompts.ReloadRestart, "err", err.Error())...)
		return
	}
	// The workingman and Step-Up supervisors relaunch on their own.
	if t.e.kind != agent.ConciergeAgent && t.e.kind != agent.SleepyHeadAgent {
		return
	}
	if !d.beginHandler() {
		return
	}
	go func() {
		defer d.handlers.Done()
		deadline := time.Now().Add(promptRestartWait)
		for d.hasSession(t.key) {
			if time.Now().After(deadline) || !d.sleepCtx(d.ctx, 50*time.Millisecond) {
				return
			}
		}
		switch t.e.kind {
		case agent.ConciergeAgent:
			if _, _, err := d.SummonConcierge(d.ctx); err != nil {
				d.audit.Log("prompt_reload_error", reloadFields(t, from, to, prompts.ReloadRestart, "err", err.Error())...)
			}
		case agent.SleepyHeadAgent:
			d.launchSleepyHead()
		}
	}()
}

// writeFileAtomic replaces path with data through a temp file in the same
// directory and a rename, so an agent re-reading it mid-write sees the old
// file or the new one, never a mix.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
