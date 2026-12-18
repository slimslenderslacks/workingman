package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

func noDaemons(context.Context) ([]api.Daemon, error) { return nil, nil }

func noChat(*testing.T) func(context.Context, *api.Client, terminal.Placement) error {
	return func(context.Context, *api.Client, terminal.Placement) error { return errors.New("chat must not start") }
}

func TestRunConciergeUsage(t *testing.T) {
	for _, args := range [][]string{{"extra"}, {"--api-token", "t"}, {"--api", "10.0.0.1:80"}, {"--placement", "window"}} {
		var errb bytes.Buffer
		if code := runConciergeWith(args, &errb, noDaemons, noChat(t)); code != 2 {
			t.Errorf("%q: exit %d, want 2 (stderr %q)", args, code, errb.String())
		}
	}
	var errb bytes.Buffer
	runConciergeWith([]string{"-h"}, &errb, noDaemons, noChat(t))
	for _, want := range []string{"usage: orch concierge", "-api", "-placement", "ctrl+t", "un-summons", "sandboxes it launched stay"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("-h lacks %q:\n%s", want, errb.String())
		}
	}
}

func TestRunConciergeNoDaemon(t *testing.T) {
	var errb bytes.Buffer
	if code := runConciergeWith(nil, &errb, noDaemons, noChat(t)); code != 1 || !strings.Contains(errb.String(), "no running daemon found") {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	two := func(context.Context) ([]api.Daemon, error) {
		return []api.Daemon{{PID: 1, Addr: "/a/api.sock"}, {PID: 2, Addr: "/b/api.sock"}}, nil
	}
	if code := runConciergeWith(nil, &errb, two, noChat(t)); code != 1 || !strings.Contains(errb.String(), "pick one with --api") {
		t.Errorf("two daemons: exit %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	// An explicit --api nothing listens on.
	if code := runConciergeWith([]string{"--api", "127.0.0.1:1", "--api-token", "t"}, &errb, noDaemons, noChat(t)); code != 1 || !strings.Contains(errb.String(), "does not answer") {
		t.Errorf("dead --api: exit %d, stderr %q", code, errb.String())
	}
}

func TestRunConciergeChatsWithTheDiscoveredDaemon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	t.Setenv(api.EnvToken, "tok")
	one := func(context.Context) ([]api.Daemon, error) { return []api.Daemon{{PID: 1, Addr: addr}}, nil }
	var (
		got    *api.Client
		placed terminal.Placement
	)
	chat := func(_ context.Context, c *api.Client, p terminal.Placement) error { got, placed = c, p; return nil }
	var errb bytes.Buffer
	if code := runConciergeWith(nil, &errb, one, chat); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if got == nil || got.Addr != addr || placed != terminal.PlacementDefault {
		t.Errorf("chat client %+v, placement %q", got, placed)
	}
	for flag, want := range map[string]terminal.Placement{"tab": terminal.PlacementTab, " Panel": terminal.PlacementPanel, "default": terminal.PlacementDefault} {
		placed = "unset"
		if code := runConciergeWith([]string{"--placement", flag}, &errb, one, chat); code != 0 || placed != want {
			t.Errorf("--placement %q: exit %d, placement %q, want %q", flag, code, placed, want)
		}
	}
	errb.Reset()
	failing := func(context.Context, *api.Client, terminal.Placement) error {
		return errors.New("the concierge is unavailable")
	}
	if code := runConciergeWith(nil, &errb, one, failing); code != 1 || !strings.Contains(errb.String(), "orch concierge: the concierge is unavailable") {
		t.Errorf("failed chat: exit %d, stderr %q", code, errb.String())
	}
}

func TestConciergeEnabled(t *testing.T) {
	cases := []struct {
		mode workingmanFlag
		acp  bool
		want bool
	}{
		{workingmanAuto, false, false},
		{workingmanAuto, true, true},
		{workingmanOn, false, false},
		{workingmanOn, true, true},
		{workingmanOff, true, false},
	}
	for _, c := range cases {
		if got, why := conciergeEnabled(c.mode, c.acp); got != c.want || why == "" {
			t.Errorf("conciergeEnabled(%q, %v) = %v, %q; want %v", c.mode, c.acp, got, why, c.want)
		}
	}
}
