package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// Prompts is the read-only view behind GET /prompts: where each template of
// the daemon's prompt store resolves (docs/proposals/agent-extensibility.md
// X.6, `orch prompts which`). The daemon's source implements it beside
// [Resources]; a source without it serves the endpoint as a 503. No API
// endpoint changes a prompt (X.8): POST /prompts/reload ([PromptReloader])
// only applies the prompt set the host's prompt dirs already hold.
type Prompts interface {
	// PromptResolution is the store's prompts.Resolution: its layers and
	// the layer and version of every template.
	PromptResolution(ctx context.Context) (any, error)
}

var errNoPrompts = fmt.Errorf("%w: this API serves no prompt store", ErrUnavailable)

// handlePrompts serves GET /prompts.
func (s *Server) handlePrompts(w http.ResponseWriter, r *http.Request) {
	p, _ := s.src.(Prompts)
	if p == nil {
		writeErr(w, errNoPrompts)
		return
	}
	v, err := p.PromptResolution(r.Context())
	writeResult(w, r, v, err)
}

// PromptReloadRequest is the POST /prompts/reload body: which live sessions
// to apply their kind's reload policy to now
// (docs/proposals/agent-extensibility.md X.3, `orch prompts reload`). Kind
// and Session narrow the selection (both empty: every live persistent
// session); Policy, when set, is used instead of the kind's policy for this
// call only. It is one of [ReloadPolicies]; anything else is a 400.
type PromptReloadRequest struct {
	Kind    string `json:"kind,omitempty"`
	Session string `json:"session,omitempty"`
	Policy  string `json:"policy,omitempty"`
}

// ReloadPolicies are the reload policies a [PromptReloadRequest] can name,
// as prompts.yaml spells them.
var ReloadPolicies = []string{"next-launch", "notify", "restart", "pin"}

// ParseReloadPolicy checks a [PromptReloadRequest.Policy], case- and
// space-insensitively: it returns one of [ReloadPolicies], or "" for none.
func ParseReloadPolicy(s string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(s))
	if p == "" {
		return "", nil
	}
	for _, v := range ReloadPolicies {
		if p == v {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: invalid reload policy %q: want one of %s", ErrInvalid, s, strings.Join(ReloadPolicies, ", "))
}

// PromptReloader is the write behind POST /prompts/reload. The daemon's
// source implements it; a source without it serves the endpoint as a 503.
type PromptReloader interface {
	// ReloadPrompts applies the reload policy to the sessions req selects
	// and replies with what it did to each. req.Policy has been through
	// [ParseReloadPolicy].
	ReloadPrompts(ctx context.Context, w WriteRequest, req PromptReloadRequest) (WriteResult, error)
}

// handleReloadPrompts serves POST /prompts/reload.
func (s *Server) handleReloadPrompts(r *http.Request, w WriteRequest) (WriteResult, error) {
	p, _ := s.src.(PromptReloader)
	if p == nil {
		return WriteResult{}, fmt.Errorf("%w: this API reloads no prompts", ErrUnavailable)
	}
	var req PromptReloadRequest
	if err := decodeBody(r, &req); err != nil {
		return WriteResult{}, err
	}
	policy, err := ParseReloadPolicy(req.Policy)
	if err != nil {
		return WriteResult{}, err
	}
	req.Policy = policy
	req.Kind, req.Session = strings.TrimSpace(req.Kind), strings.TrimSpace(req.Session)
	return p.ReloadPrompts(r.Context(), w, req)
}
