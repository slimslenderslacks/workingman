package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
)

// TestRemoteStreamResumesAndResets drives the API backend's read side
// against a scripted SSE server: the first stream drops after one event,
// the second must resume with its id as Last-Event-ID and gets a reset,
// which makes the store refetch the lists.
func TestRemoteStreamResumesAndResets(t *testing.T) {
	var (
		mu      sync.Mutex
		streams []string // the Last-Event-ID of each /events request
		lists   int
		status  = "working"
	)
	project := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return map[string]any{"id": "p_0.beta", "work_stream": "beta", "path": "/nowhere/beta/project.yaml", "status": status}
	}
	frame := func(w http.ResponseWriter, id string, e api.Event) {
		b, _ := json.Marshal(e)
		if id != "" {
			fmt.Fprintf(w, "id: %s\n", id)
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	list := func(w http.ResponseWriter, items ...any) {
		if items == nil {
			items = []any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case api.Prefix + "/projects":
			mu.Lock()
			lists++
			mu.Unlock()
			list(w, project())
		case api.Prefix + "/projects/p_0.beta/tasks", api.Prefix + "/sessions", api.Prefix + "/messages":
			list(w)
		case api.Prefix + "/events":
			mu.Lock()
			streams = append(streams, r.Header.Get("Last-Event-ID"))
			n := len(streams)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			switch n {
			case 1:
				hello, _ := json.Marshal(api.Hello{Replay: api.ReplayFull})
				frame(w, "", api.Event{Type: api.EventHello, Data: hello})
				frame(w, "", api.NewEvent(api.EventProjectCreated, "p_0.beta", api.CauseDaemon, project()))
				// The stream drops here; the client resumes after e1.7.
				frame(w, "e1.7", api.NewEvent(api.EventProjectRemoved, "p_0.beta", api.CauseFile, map[string]any{"id": "p_0.gone"}))
			case 2:
				mu.Lock()
				status = "stopped"
				mu.Unlock()
				hello, _ := json.Marshal(api.Hello{Replay: api.ReplayReset})
				frame(w, "", api.Event{Type: api.EventHello, Data: hello})
				frame(w, "e2.1", api.Event{Type: api.EventReset, Data: json.RawMessage(`{"cursor":1}`)})
				<-r.Context().Done()
			default:
				<-r.Context().Done()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &api.Client{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: "tok"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, err := NewAPIBackend(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if b.ReadFiles {
		t.Error("ReadFiles is set for a loopback address")
	}
	feeds := b.Open(ctx)
	pv := recv(t, feeds.Projects, func(v []ProjectView) bool { return len(v) == 1 && v[0].Status == "stopped" })
	if pv[0].Name != "beta" {
		t.Errorf("project = %+v", pv[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(streams) < 2 || streams[0] != "" || streams[1] != "e1.7" {
		t.Errorf("Last-Event-ID per stream = %q, want \"\" then e1.7", streams)
	}
	if lists < 2 {
		t.Errorf("projects listed %d times, want the initial read and the reset's refetch", lists)
	}
	if id, ok := b.index.project("/nowhere/beta/project.yaml"); !ok || id != "p_0.beta" {
		t.Errorf("index = %q, %v", id, ok)
	}
}
