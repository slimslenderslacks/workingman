package conciergetui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
)

func TestAPIClient(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []string
	)
	unsummonStatus := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case api.Prefix + "/agents/concierge/summon":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"kind":"concierge","session":"sandbox-concierge","existing":false}`))
		case api.Prefix + "/agents/concierge/unsummon":
			w.WriteHeader(unsummonStatus)
			w.Write([]byte(`{"error":{"code":"not_found","message":"no concierge"}}`))
		case api.Prefix + "/interactive-sessions":
			w.Write([]byte(`{"items":[{"name":"ix-demo","kind":"concierge","sandbox":"ix-demo","cwd":"/src","status":"running"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := APIClient(&api.Client{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: "t"})
	ctx := context.Background()

	sid, existing, err := c.Summon(ctx)
	if err != nil || sid != SessionKey || existing {
		t.Errorf("Summon = %q, %v, %v", sid, existing, err)
	}
	list, err := c.Sandboxes(ctx)
	if err != nil || len(list) != 1 || list[0] != (Sandbox{Name: "ix-demo", Kind: SandboxKind, Sandbox: "ix-demo", Cwd: "/src", Status: "running"}) {
		t.Errorf("Sandboxes = %+v, %v", list, err)
	}
	if err := c.Unsummon(ctx); err != nil {
		t.Errorf("Unsummon: %v", err)
	}
	unsummonStatus = http.StatusNotFound
	if err := c.Unsummon(ctx); err != nil {
		t.Errorf("Unsummon of none: %v", err)
	}
	unsummonStatus = http.StatusInternalServerError
	if err := c.Unsummon(ctx); err == nil {
		t.Error("Unsummon ignored a 500")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls[0] != "POST "+api.Prefix+"/agents/concierge/summon" {
		t.Errorf("calls %q", calls)
	}
}
