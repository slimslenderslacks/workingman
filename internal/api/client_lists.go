package api

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The list helpers below read the list endpoints a client renders. The
// item types belong to the daemon (which implements [Resources]), so the
// caller names T; json.RawMessage or map[string]any read any of them.

// GetList reads a list endpoint (path includes [Prefix]) into its envelope.
func GetList[T any](ctx context.Context, c *Client, path string, query url.Values) (List[T], error) {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var l List[T]
	if err := c.Get(ctx, path, &l); err != nil {
		return List[T]{}, err
	}
	if l.Items == nil {
		l.Items = []T{}
	}
	return l, nil
}

// ListProjects is GET /projects. q.Root < 0 lists every root (the server's
// default); 0 and up keeps that root's projects only, so set it to -1 for
// all. An empty q.Hidden is the server's default, HiddenFalse.
func ListProjects[T any](ctx context.Context, c *Client, q ProjectQuery) (List[T], error) {
	v := url.Values{}
	if len(q.Status) > 0 {
		v.Set("status", strings.Join(q.Status, ","))
	}
	if q.Hidden != "" {
		v.Set("hidden", q.Hidden)
	}
	if q.Root >= 0 {
		v.Set("root", strconv.Itoa(q.Root))
	}
	if q.Q != "" {
		v.Set("q", q.Q)
	}
	return GetList[T](ctx, c, Prefix+"/projects", v)
}

// ListTasks is GET /projects/{id}/tasks, keeping the tasks whose status is
// listed (all when none is).
func ListTasks[T any](ctx context.Context, c *Client, project string, status ...string) (List[T], error) {
	v := url.Values{}
	if len(status) > 0 {
		v.Set("status", strings.Join(status, ","))
	}
	return GetList[T](ctx, c, Prefix+"/projects/"+url.PathEscape(project)+"/tasks", v)
}

// ListSessions is GET /sessions.
func ListSessions[T any](ctx context.Context, c *Client, q SessionQuery) (List[T], error) {
	v := url.Values{}
	if q.Project != "" {
		v.Set("project", q.Project)
	}
	if len(q.Kind) > 0 {
		v.Set("kind", strings.Join(q.Kind, ","))
	}
	if q.Live != nil {
		v.Set("live", strconv.FormatBool(*q.Live))
	}
	return GetList[T](ctx, c, Prefix+"/sessions", v)
}

// ListMessages is GET /messages. An empty q.State is the server's default,
// MessagesOpen.
func ListMessages[T any](ctx context.Context, c *Client, q MessageQuery) (List[T], error) {
	v := url.Values{}
	if q.State != "" {
		v.Set("state", q.State)
	}
	if !q.Since.IsZero() {
		v.Set("since", q.Since.UTC().Format(time.RFC3339))
	}
	return GetList[T](ctx, c, Prefix+"/messages", v)
}

// ListInteractiveSessions is GET /interactive-sessions.
func ListInteractiveSessions[T any](ctx context.Context, c *Client) (List[T], error) {
	return GetList[T](ctx, c, Prefix+"/interactive-sessions", nil)
}

// ListAgents is GET /agents.
func ListAgents[T any](ctx context.Context, c *Client) (List[T], error) {
	return GetList[T](ctx, c, Prefix+"/agents", nil)
}
