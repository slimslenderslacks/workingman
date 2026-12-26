package daemon

import (
	"context"
	"fmt"
	"sort"
	"strconv"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/prompts"
)

// PromptReloadResult is POST /prompts/reload's reply: what `orch prompts
// reload` did to each session it selected
// (docs/proposals/agent-extensibility.md X.3, "The operator can force it").
type PromptReloadResult struct {
	Sessions []PromptReload `json:"sessions"`
}

// PromptReload is one session's line of a PromptReloadResult.
type PromptReload struct {
	// Session is the session's id (its ACP session id).
	Session string `json:"session"`
	Kind    string `json:"kind"`
	// Policy is the policy applied: the request's, else the kind's.
	Policy string `json:"policy"`
	// From is the version the session had been sent, and To the version
	// the prompt store renders for its kind now.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Outcome is reloaded, restart_queued, up_to_date, skipped or error;
	// Reason says why for the last two.
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// PersistentPromptKinds names the kinds whose live sessions a reload can
// change (persistentPromptKinds), sorted.
func PersistentPromptKinds() []string {
	out := make([]string, 0, len(persistentPromptKinds))
	for k := range persistentPromptKinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ReloadPrompts is POST /prompts/reload.
func (s apiSource) ReloadPrompts(_ context.Context, w api.WriteRequest, req api.PromptReloadRequest) (api.WriteResult, error) {
	res, err := s.d.ReloadPrompts(req.Kind, req.Session, prompts.ReloadPolicy(req.Policy))
	if err != nil {
		return api.WriteResult{}, err
	}
	noop := true
	for _, r := range res.Sessions {
		if r.Outcome == reloadReloaded || r.Outcome == reloadRestartQueued {
			noop = false
		}
	}
	return api.WriteResult{Noop: noop, Body: res, Path: "prompts"}, nil
}

// ReloadPrompts applies each selected live session's reload policy now,
// instead of at the checker's next pass: the sessions of kind (any kind when
// empty), or the one session whose id or session-map key is sessionID. With
// neither, every live persistent session; an ephemeral one is only listed
// when its kind or id is named. A non-empty override is used
// instead of the kind's policy for this call, so `--policy restart` gives a
// session a clean start even when its prompt has not changed. An ephemeral
// session keeps what it launched with whatever the override: its
// instructions.md is never rewritten under it.
//
// The errors are the API's: an unknown kind is api.ErrInvalid, a session
// that is not live api.ErrNotFound.
func (d *Daemon) ReloadPrompts(kind, sessionID string, override prompts.ReloadPolicy) (PromptReloadResult, error) {
	out := PromptReloadResult{Sessions: []PromptReload{}}
	var want agent.Kind
	if kind != "" {
		k, ok := agent.ParseKind(kind)
		if !ok {
			return out, fmt.Errorf("%w: unknown agent kind %q", api.ErrInvalid, kind)
		}
		want = k
	}
	d.promptReload.apply.Lock()
	defer d.promptReload.apply.Unlock()
	live := d.trackedPrompts(func(e sessionEntry) bool {
		if kind != "" && e.kind != want {
			return false
		}
		// Named outright, an ephemeral session is reported (as skipped).
		return kind != "" || sessionID != "" || persistentPromptKinds[e.kind.String()]
	})
	if sessionID != "" {
		var keep []trackedPrompt
		for _, t := range live {
			if t.id == sessionID || t.key == sessionID {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			return out, fmt.Errorf("%w: no live session %q", api.ErrNotFound, sessionID)
		}
		live = keep
	}
	sort.Slice(live, func(i, j int) bool { return live[i].id < live[j].id })

	d.audit.Log("prompt_reload_requested", "kind", kind, "session", sessionID, "policy", string(override), "sessions", strconv.Itoa(len(live)))
	store := d.PromptStore()
	cfg := store.Config()
	for _, t := range live {
		out.Sessions = append(out.Sessions, d.forcePromptReload(store, cfg, t, override))
	}
	return out, nil
}

// forcePromptReload applies t's policy, or override, now.
func (d *Daemon) forcePromptReload(store *prompts.Store, cfg prompts.Config, t trackedPrompt, override prompts.ReloadPolicy) PromptReload {
	persistent := persistentPromptKinds[t.e.kind.String()]
	policy := reloadPolicy(cfg, t.e.kind)
	if override != "" && persistent {
		policy = override
	}
	from := t.e.config.Prompt.Version
	row := PromptReload{Session: t.id, Kind: t.e.kind.String(), Policy: string(policy), From: from}
	v, err := store.Version(t.e.kind)
	if err != nil {
		row.Outcome, row.Reason = reloadError, err.Error()
		return row
	}
	to := prompts.ShortVersion(v)
	row.To = to
	var res reloadResult
	switch {
	case !persistent:
		res = reloadResult{outcome: reloadSkipped, reason: "an ephemeral kind keeps the prompt it launched with; the next launch gets the current version"}
		if to == from {
			res = reloadResult{outcome: reloadUpToDate}
		}
	case policy == prompts.ReloadRestart:
		// A forced restart needs no new version: it is for a clean context.
		res = d.applyPromptReload(store, t, policy, from, to)
	case to == from:
		res = reloadResult{outcome: reloadUpToDate}
	case from == "":
		res = reloadResult{outcome: reloadSkipped, reason: "no prompt version was recorded at launch"}
	default:
		res = d.applyPromptReload(store, t, policy, from, to)
	}
	row.Outcome, row.Reason = res.outcome, res.reason
	return row
}
