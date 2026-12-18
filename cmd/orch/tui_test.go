package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
)

func TestParseTUIFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    tuiOptions
		wantErr string
	}{
		{name: "standalone", args: []string{"--root", "/r1", "--root", "/r2"}, want: tuiOptions{roots: []string{"/r1", "/r2"}}},
		{name: "socket", args: []string{"--api", "/home/u/.workingman/api.sock"}, want: tuiOptions{api: "/home/u/.workingman/api.sock"}},
		{name: "loopback with token", args: []string{"--api", "127.0.0.1:7078", "--api-token", "t0k"}, want: tuiOptions{api: "127.0.0.1:7078", token: "t0k"}},
		{name: "localhost with token file", args: []string{"--api=localhost:9000", "--api-token-file", "/tmp/tok"}, want: tuiOptions{api: "localhost:9000", tokenFile: "/tmp/tok"}},
		{name: "ipv6 loopback", args: []string{"--api", "[::1]:7078"}, want: tuiOptions{api: "[::1]:7078"}},
		{name: "remote host", args: []string{"--api", "10.0.0.5:7078"}, wantErr: "only a loopback address"},
		{name: "no port", args: []string{"--api", "localhost"}, wantErr: "want a unix socket path or a loopback host:port"},
		{name: "roots with api", args: []string{"--api", "/s.sock", "--root", "/r"}, wantErr: "--root and --api do not mix"},
		{name: "token without api", args: []string{"--api-token", "x"}, wantErr: "need --api"},
		{name: "stray argument", args: []string{"extra"}, wantErr: "unexpected argument"},
		{name: "discover", args: nil, want: tuiOptions{}},
		{name: "no-api", args: []string{"--no-api"}, want: tuiOptions{noAPI: true}},
		{name: "api off", args: []string{"--api=off"}, want: tuiOptions{noAPI: true}},
		{name: "no-api with roots", args: []string{"--no-api", "--root", "/r"}, want: tuiOptions{roots: []string{"/r"}, noAPI: true}},
		{name: "api and no-api", args: []string{"--api", "/s.sock", "--no-api"}, wantErr: "--api and --no-api do not mix"},
		{name: "token with api off", args: []string{"--api=off", "--api-token", "x"}, wantErr: "need --api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			got, err := parseTUIFlags(tc.args, &stderr)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.api != tc.want.api || got.noAPI != tc.want.noAPI || got.token != tc.want.token || got.tokenFile != tc.want.tokenFile || strings.Join(got.roots, ",") != strings.Join(tc.want.roots, ",") {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	var stderr bytes.Buffer
	if _, err := parseTUIFlags([]string{"-h"}, &stderr); !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr.String(), "orch tui --api") || !strings.Contains(stderr.String(), "--no-api") {
		t.Errorf("-h: err = %v, usage = %q", err, stderr.String())
	}
}

func TestTUIAPIClientToken(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "api.sock")
	write := func(path, tok string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(api.TokenPath(dir), "beside")
	other := filepath.Join(dir, "other-token")
	write(other, "from-file")

	t.Setenv(api.EnvToken, "")
	for _, tc := range []struct {
		name string
		o    tuiOptions
		env  string
		want string
	}{
		{"flag wins", tuiOptions{api: sock, token: "flag", tokenFile: other}, "env", "flag"},
		{"file next", tuiOptions{api: sock, tokenFile: other}, "env", "from-file"},
		{"env next", tuiOptions{api: sock}, "env", "env"},
		{"beside the socket last", tuiOptions{api: sock}, "", "beside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(api.EnvToken, tc.env)
			c, err := tuiAPIClient(tc.o)
			if err != nil {
				t.Fatal(err)
			}
			if c.Token != tc.want || c.Addr != sock {
				t.Errorf("client = %+v, want token %q", c, tc.want)
			}
		})
	}

	t.Run("missing token names orch api token", func(t *testing.T) {
		t.Setenv(api.EnvToken, "")
		_, err := tuiAPIClient(tuiOptions{api: filepath.Join(t.TempDir(), "api.sock")})
		if err == nil || !strings.Contains(err.Error(), "orch api token") {
			t.Errorf("err = %v", err)
		}
	})
}

// TestTUIWarnings: the backend's warnings, held while the TUI has the
// screen, print once each when it exits, and no more than maxTUIWarnings.
func TestTUIWarnings(t *testing.T) {
	var w tuiWarnings
	w.add("a")
	w.add("b")
	w.add("a")
	var out bytes.Buffer
	w.print(&out)
	if got, want := out.String(), "orch tui: warning: a\norch tui: warning: b\n"; got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
	for i := range 2 * maxTUIWarnings {
		w.add(strings.Repeat("x", i+1))
	}
	out.Reset()
	w.print(&out)
	if n := strings.Count(out.String(), "\n"); n != maxTUIWarnings {
		t.Fatalf("printed %d warnings, want %d", n, maxTUIWarnings)
	}
}
