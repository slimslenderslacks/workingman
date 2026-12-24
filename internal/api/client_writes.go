package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// WriteOptions are a write's optional headers.
type WriteOptions struct {
	// IfMatch is the etag the caller last saw (a project's or a task's),
	// sent as If-Match. stop, start, wolf, review, retry and a task edit
	// need it (see [IfMatchRequired], [TaskIfMatchRequired]); "*" admits
	// any existing resource.
	IfMatch string
	// IdempotencyKey, when set, makes a retry of the same write get the
	// first response instead of being done twice.
	IdempotencyKey string
}

// WriteResponse is a successful write's reply: 202 with the resource as the
// file now is, or 200 when nothing needed writing ([WriteResponse.Noop]).
type WriteResponse struct {
	Status int
	// ETag is the written resource's etag ("" for none), to send as
	// If-Match on the next write.
	ETag string
	// Body is the response body, the resource as written.
	Body json.RawMessage
}

// Noop reports that the write changed nothing.
func (r WriteResponse) Noop() bool { return r.Status == http.StatusOK }

// Do sends a request with the bearer token and, when body is not nil, body
// as JSON; a 2xx response's JSON body is decoded into out unless out is
// nil. Any other status is a [*StatusError]. path includes [Prefix].
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	res, err := c.Write(ctx, method, path, WriteOptions{}, body)
	if err != nil || out == nil || len(bytes.TrimSpace(res.Body)) == 0 {
		return err
	}
	return json.Unmarshal(res.Body, out)
}

// Write is [Client.Do] with the write headers of opts, returning the reply
// whole.
func (c *Client) Write(ctx context.Context, method, path string, opts WriteOptions, body any) (WriteResponse, error) {
	req, err := c.requestMethod(ctx, method, path, body)
	if err != nil {
		return WriteResponse{}, err
	}
	if opts.IfMatch != "" {
		req.Header.Set("If-Match", opts.IfMatch)
	}
	if opts.IdempotencyKey != "" {
		req.Header.Set(HeaderIdempotencyKey, opts.IdempotencyKey)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return WriteResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return WriteResponse{}, statusError(resp)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return WriteResponse{}, fmt.Errorf("api: read response: %w", err)
	}
	return WriteResponse{Status: resp.StatusCode, ETag: resp.Header.Get("ETag"), Body: b}, nil
}

// ProjectAction runs one of [ProjectActions] on a project: POST
// /projects/{id}/actions/{action}. stop, start, wolf and review need
// opts.IfMatch with the project's etag.
func (c *Client) ProjectAction(ctx context.Context, project, action string, req ProjectActionRequest, opts WriteOptions) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/projects/"+url.PathEscape(project)+"/actions/"+url.PathEscape(action), opts, req)
}

// TaskAction runs one of [TaskActions] on a task: POST
// /projects/{id}/tasks/{name}/actions/{action}. retry needs opts.IfMatch
// with the task's etag.
func (c *Client) TaskAction(ctx context.Context, project, task, action string, req TaskActionRequest, opts WriteOptions) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, taskPath(project, task)+"/actions/"+url.PathEscape(action), opts, req)
}

// EditTask applies a merge-patch to a task's inputs: PATCH
// /projects/{id}/tasks/{name}. It needs opts.IfMatch with the task's etag.
func (c *Client) EditTask(ctx context.Context, project, task string, patch TaskPatch, opts WriteOptions) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPatch, taskPath(project, task), opts, patch)
}

// AnswerMessage answers an operator request with one of its options or a
// free-text response: POST /messages/{id}/answer.
func (c *Client) AnswerMessage(ctx context.Context, id string, req AnswerRequest) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/messages/"+url.PathEscape(id)+"/answer", WriteOptions{}, req)
}

// DismissMessage dismisses an operator notification: POST
// /messages/{id}/dismiss.
func (c *Client) DismissMessage(ctx context.Context, id string) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/messages/"+url.PathEscape(id)+"/dismiss", WriteOptions{}, nil)
}

// SummonAgent starts (or finds) a helper agent the daemon runs on demand:
// POST /agents/{kind}/summon, with no body. The body is the daemon's
// Summoned.
func (c *Client) SummonAgent(ctx context.Context, kind string) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/agents/"+url.PathEscape(kind)+"/summon", WriteOptions{}, nil)
}

// SummonAgentWith is [Client.SummonAgent] with a body: req's placement
// becomes the concierge's default terminal placement. A summon of the agent
// already running applies it too.
func (c *Client) SummonAgentWith(ctx context.Context, kind string, req SummonRequest) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/agents/"+url.PathEscape(kind)+"/summon", WriteOptions{}, req)
}

// UnsummonAgent kills a summoned helper agent, by kind or ACP session id:
// POST /agents/{kind}/unsummon.
func (c *Client) UnsummonAgent(ctx context.Context, kind string) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/agents/"+url.PathEscape(kind)+"/unsummon", WriteOptions{}, nil)
}

// RestartInteractive reopens an interactive session in a new tab of the
// daemon's terminal: POST /interactive-sessions/{name}/restart.
func (c *Client) RestartInteractive(ctx context.Context, name string) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/interactive-sessions/"+url.PathEscape(name)+"/restart", WriteOptions{}, nil)
}

// ReloadPrompts applies the reload policy to the live sessions req selects:
// POST /prompts/reload. The body is the daemon's PromptReloadResult.
func (c *Client) ReloadPrompts(ctx context.Context, req PromptReloadRequest) (WriteResponse, error) {
	return c.Write(ctx, http.MethodPost, Prefix+"/prompts/reload", WriteOptions{}, req)
}

// DeleteInteractive removes an exited interactive session and its sandbox:
// DELETE /interactive-sessions/{name}.
func (c *Client) DeleteInteractive(ctx context.Context, name string) (WriteResponse, error) {
	return c.Write(ctx, http.MethodDelete, Prefix+"/interactive-sessions/"+url.PathEscape(name), WriteOptions{}, nil)
}

func taskPath(project, task string) string {
	return Prefix + "/projects/" + url.PathEscape(project) + "/tasks/" + url.PathEscape(task)
}

// MarshalJSON writes the merge-patch [TaskPatch.UnmarshalJSON] reads: only
// the fields set, with touches null when TouchesSet and Touches is nil.
func (p TaskPatch) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	if p.Description != nil {
		m["description"] = *p.Description
	}
	if p.DependsOn != nil {
		m["depends_on"] = *p.DependsOn
	}
	if p.TouchesSet {
		if p.Touches == nil {
			m["touches"] = nil
		} else {
			m["touches"] = *p.Touches
		}
	}
	if p.Areas != nil {
		m["areas"] = *p.Areas
	}
	if p.Harness != nil {
		m["harness"] = *p.Harness
	}
	return json.Marshal(m)
}
