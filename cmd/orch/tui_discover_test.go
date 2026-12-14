package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/daemon"
)

func TestChooseTUIMode(t *testing.T) {
	started := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	one := api.Daemon{PID: 101, Mode: api.ModeUnix, Addr: "/a/api.sock", TokenPath: "/a/api/token", Roots: []string{"/w1"}, StartedAt: started}
	two := api.Daemon{PID: 202, Mode: api.ModeLoopback, Addr: "127.0.0.1:7078", TokenPath: "/b/api/token", Roots: []string{"/w2", "/w3"}, StartedAt: started.Add(time.Hour)}
	for _, tc := range []struct {
		name       string
		o          tuiOptions
		daemons    []api.Daemon
		want       tuiMode
		wantDaemon int // pid of the daemon attached to; 0 for none
		wantErr    []string
	}{
		{name: "none is file mode", o: tuiOptions{}, want: tuiMode{}},
		{name: "one is attached to", o: tuiOptions{}, daemons: []api.Daemon{one}, want: tuiMode{api: one.Addr, tokenFile: one.TokenPath}, wantDaemon: 101},
		{name: "one loopback is attached to", o: tuiOptions{}, daemons: []api.Daemon{two}, want: tuiMode{api: two.Addr, tokenFile: two.TokenPath}, wantDaemon: 202},
		{name: "legacy without token path", o: tuiOptions{}, daemons: []api.Daemon{{Addr: "/l/api.sock"}}, want: tuiMode{api: "/l/api.sock"}, wantDaemon: -1},
		{name: "several are an error", o: tuiOptions{}, daemons: []api.Daemon{one, two}, wantErr: []string{
			"2 daemons are running", "--api <address>",
			"pid 101", "--api /a/api.sock", "roots /w1", started.Local().Format(time.RFC3339),
			"pid 202", "--api 127.0.0.1:7078", "roots /w2,/w3",
		}},
		{name: "explicit api wins over one", o: tuiOptions{api: "/x/api.sock", tokenFile: "/x/tok"}, daemons: []api.Daemon{one}, want: tuiMode{api: "/x/api.sock", tokenFile: "/x/tok"}},
		{name: "explicit api wins over several", o: tuiOptions{api: "/x/api.sock"}, daemons: []api.Daemon{one, two}, want: tuiMode{api: "/x/api.sock"}},
		{name: "no-api forces files", o: tuiOptions{noAPI: true}, daemons: []api.Daemon{one}, want: tuiMode{}},
		{name: "no-api with several", o: tuiOptions{noAPI: true}, daemons: []api.Daemon{one, two}, want: tuiMode{}},
		{name: "roots mean files", o: tuiOptions{roots: []string{"/r"}}, daemons: []api.Daemon{one}, want: tuiMode{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := chooseTUIMode(tc.o, tc.daemons)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("got %+v, want an error", got)
				}
				for _, w := range tc.wantErr {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("err = %q, want %q in it", err, w)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.api != tc.want.api || got.tokenFile != tc.want.tokenFile {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			switch {
			case tc.wantDaemon == 0 && got.daemon != nil:
				t.Errorf("daemon = %+v, want none", got.daemon)
			case tc.wantDaemon != 0 && got.daemon == nil:
				t.Errorf("daemon = nil, want one")
			case tc.wantDaemon > 0 && got.daemon.PID != tc.wantDaemon:
				t.Errorf("daemon pid = %d, want %d", got.daemon.PID, tc.wantDaemon)
			}
		})
	}
}

func TestWantsDiscovery(t *testing.T) {
	for _, tc := range []struct {
		o    tuiOptions
		want bool
	}{
		{tuiOptions{}, true},
		{tuiOptions{sessionsRoot: "/s"}, true},
		{tuiOptions{api: "/a.sock"}, false},
		{tuiOptions{noAPI: true}, false},
		{tuiOptions{roots: []string{"/r"}}, false},
	} {
		if got := wantsDiscovery(tc.o); got != tc.want {
			t.Errorf("wantsDiscovery(%+v) = %v, want %v", tc.o, got, tc.want)
		}
	}
}

// resolveTUIMode only looks for daemons when the flags leave it open, and
// a failing lookup falls back to the files.
func TestResolveTUIModeDiscovery(t *testing.T) {
	ctx := context.Background()
	calls := 0
	found := func(context.Context) ([]api.Daemon, error) {
		calls++
		return []api.Daemon{{PID: 7, Addr: "/d/api.sock"}}, nil
	}
	var stderr bytes.Buffer
	for _, o := range []tuiOptions{{api: "/x.sock"}, {noAPI: true}, {roots: []string{"/r"}}} {
		if _, err := resolveTUIMode(ctx, o, found, &stderr); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 0 {
		t.Errorf("discovered %d times with the mode already decided", calls)
	}
	m, err := resolveTUIMode(ctx, tuiOptions{}, found, &stderr)
	if err != nil || m.api != "/d/api.sock" || calls != 1 {
		t.Errorf("mode = %+v, err = %v, calls = %d", m, err, calls)
	}

	broken := func(context.Context) ([]api.Daemon, error) { return nil, errors.New("registry unreadable") }
	m, err = resolveTUIMode(ctx, tuiOptions{}, broken, &stderr)
	if err != nil || m.api != "" {
		t.Errorf("broken registry: mode = %+v, err = %v, want the files", m, err)
	}
	if !strings.Contains(stderr.String(), "registry unreadable") {
		t.Errorf("stderr = %q, want the discovery error", stderr.String())
	}
}

// End to end against real unix-socket servers recording themselves in a
// temp registry: none is file mode, one is attached to (its token works),
// two are an error naming both, and --api / --no-api still win.
func TestTUIDiscoversRunningDaemon(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "wmtui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	registry := filepath.Join(base, "daemons")
	t.Setenv(api.EnvDaemonsDir, registry)
	t.Setenv(api.EnvToken, "")
	ctx := context.Background()
	var stderr bytes.Buffer

	resolve := func(o tuiOptions) (tuiMode, error) {
		t.Helper()
		return resolveTUIMode(ctx, o, api.Discover, &stderr)
	}

	if m, err := resolve(tuiOptions{}); err != nil || m.api != "" {
		t.Fatalf("no daemon: mode = %+v, err = %v, want the files", m, err)
	}

	start := func(name string, pid int) string {
		t.Helper()
		dir := filepath.Join(base, name)
		cfg, err := api.ParseConfig("unix", "", dir)
		if err != nil {
			t.Fatal(err)
		}
		src := &statusAPISource{hub: api.NewHub(name, 10), snap: &daemon.Snapshot{
			Version: daemon.SnapshotVersion, GeneratedAt: time.Now().UTC(), Source: daemon.SnapshotSourceDaemon,
			Daemon: &daemon.DaemonInfo{State: daemon.DaemonStateRunning, PID: pid},
		}}
		s := api.New(cfg, src)
		s.Registry = registry
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(context.Background()) })
		return cfg.Listen
	}
	sock1 := start("one", 1111)

	m, err := resolve(tuiOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m.api != sock1 || m.daemon == nil {
		t.Fatalf("one daemon: mode = %+v, want to attach to %s", m, sock1)
	}
	o := tuiOptions{api: m.api, tokenFile: m.tokenFile}
	c, err := tuiAPIClient(o)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := c.Get(ctx, api.Prefix+"/status", &st); err != nil {
		t.Fatalf("GET /status on the discovered daemon: %v", err)
	}

	if m, err := resolve(tuiOptions{noAPI: true}); err != nil || m.api != "" {
		t.Errorf("--no-api: mode = %+v, err = %v, want the files", m, err)
	}

	sock2 := start("two", 2222)
	_, err = resolve(tuiOptions{})
	if err == nil {
		t.Fatal("two daemons: no error")
	}
	for _, w := range []string{"2 daemons are running", "--api " + sock1, "--api " + sock2, "--api <address>"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("err = %q, want %q in it", err, w)
		}
	}
	if m, err := resolve(tuiOptions{api: sock2}); err != nil || m.api != sock2 || m.daemon != nil {
		t.Errorf("--api with two daemons: mode = %+v, err = %v", m, err)
	}
}
