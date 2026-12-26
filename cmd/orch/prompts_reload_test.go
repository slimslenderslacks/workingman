package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/daemon"
)

// reload posts the selection to the daemon's API and prints what it did to
// each session; an error outcome exits 1, a bad policy 2.
func TestPromptsReload(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), ".workingman", "sessions")
	dir := filepath.Dir(sessions)
	tok, _, err := api.EnsureToken(api.TokenPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	var got []api.PromptReloadRequest
	reply := daemon.PromptReloadResult{Sessions: []daemon.PromptReload{
		{Session: "workingman-agent", Kind: "workingman", Policy: "restart", From: "aaaaaaaaaaaa", To: "aaaaaaaaaaaa", Outcome: "restart_queued"},
	}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != api.Prefix+"/prompts/reload" || r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		var req api.PromptReloadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got = append(got, req)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	env := promptsEnv(t)
	args := []string{"reload", "--sessions-root", sessions, "--api-listen", u.Host}

	code, out, errb := runPromptsCmd(t, env, append(args, "--kind", "workingman", "--policy", "restart")...)
	if code != 0 || !strings.Contains(out, "workingman-agent") || !strings.Contains(out, "restart_queued") {
		t.Errorf("reload = %d\n%s\n%s", code, out, errb)
	}
	if len(got) != 1 || got[0] != (api.PromptReloadRequest{Kind: "workingman", Policy: "restart"}) {
		t.Errorf("daemon got %+v", got)
	}

	reply.Sessions[0].Outcome, reply.Sessions[0].Reason = "error", "disk full"
	code, out, _ = runPromptsCmd(t, env, append(args, "--json")...)
	var res daemon.PromptReloadResult
	if code != 1 || json.Unmarshal([]byte(out), &res) != nil || len(res.Sessions) != 1 || res.Sessions[0].Reason != "disk full" {
		t.Errorf("reload --json with an error = %d\n%s", code, out)
	}

	if code, _, errb := runPromptsCmd(t, env, append(args, "--policy", "sometimes")...); code != 2 || !strings.Contains(errb, "invalid reload policy") {
		t.Errorf("reload --policy sometimes = %d: %s", code, errb)
	}
	ts.Close()
	if code, _, errb := runPromptsCmd(t, env, args...); code != 1 || !strings.Contains(errb, "orch prompts reload:") {
		t.Errorf("reload with the daemon down = %d: %s", code, errb)
	}
}
