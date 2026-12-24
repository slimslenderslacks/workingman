package api

import (
	"context"
	"fmt"
	"net/http"
)

// Prompts is the read-only view behind GET /prompts: where each template of
// the daemon's prompt store resolves (docs/proposals/agent-extensibility.md
// X.6, `orch prompts which`). The daemon's source implements it beside
// [Resources]; a source without it serves the endpoint as a 503. There is no
// write: no API endpoint changes a prompt (X.8).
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
