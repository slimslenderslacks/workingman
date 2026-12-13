package api

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestMain points the registry at a temp dir, so no test server records
// itself in the real ~/.workingman/daemons.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "wmdaemons")
	if err != nil {
		panic(err)
	}
	os.Setenv(EnvDaemonsDir, dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// startUnix starts a unix-socket server under base (socket base/api.sock,
// token base/api/token) recording itself in registry.
func startUnix(t *testing.T, base, registry string, info any) *Server {
	t.Helper()
	cfg := Config{Mode: ModeUnix, Listen: SocketPath(base), TokenPath: TokenPath(base)}
	s := New(cfg, &fakeSource{info: info})
	s.Registry = registry
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background()) })
	return s
}

// deadPID is the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func discover(t *testing.T, o DiscoverOptions) []Daemon {
	t.Helper()
	ds, err := DiscoverWith(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func TestDaemonsDirEnvOverride(t *testing.T) {
	t.Setenv(EnvDaemonsDir, "/x/daemons")
	if d, _ := DaemonsDir(); d != "/x/daemons" {
		t.Errorf("DaemonsDir = %q", d)
	}
	t.Setenv(EnvDaemonsDir, "")
	t.Setenv("HOME", "/home/u")
	if d, _ := DaemonsDir(); d != "/home/u/.workingman/daemons" {
		t.Errorf("DaemonsDir = %q", d)
	}
}

func TestRegistryRecordWrittenAndRemoved(t *testing.T) {
	base := shortTempDir(t)
	reg := filepath.Join(base, "daemons")
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := startUnix(t, base, reg, map[string]any{
		"pid": 1, "started_at": started, "sessions_root": "/s", "roots": []string{"/r1", "/r2"},
	})

	ents, err := os.ReadDir(reg)
	if err != nil || len(ents) != 1 {
		t.Fatalf("registry = %v, %v; want one record", ents, err)
	}
	if di, _ := os.Stat(reg); di.Mode().Perm() != 0o700 {
		t.Errorf("registry mode = %v, want 0700", di.Mode().Perm())
	}
	path := filepath.Join(reg, ents[0].Name())
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v, want 0600", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	var d Daemon
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	if d.PID != os.Getpid() || d.Mode != ModeUnix || d.Addr != SocketPath(base) || d.TokenPath != TokenPath(base) ||
		d.SessionsRoot != "/s" || len(d.Roots) != 2 || !d.StartedAt.Equal(started) || d.Version == "" {
		t.Errorf("record = %+v", d)
	}

	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("record still there after Close: %v", err)
	}
}

func TestRegistryDisabled(t *testing.T) {
	base := shortTempDir(t)
	reg := filepath.Join(base, "daemons")
	startUnix(t, base, "-", nil)
	if _, err := os.Stat(reg); !os.IsNotExist(err) {
		t.Errorf("registry created with Registry \"-\": %v", err)
	}
}

func TestDiscoverZeroOneMany(t *testing.T) {
	root := shortTempDir(t)
	reg := filepath.Join(root, "daemons")
	if ds := discover(t, DiscoverOptions{Dir: reg}); len(ds) != 0 {
		t.Fatalf("no registry: %+v", ds)
	}

	a := filepath.Join(root, "a")
	startUnix(t, a, reg, map[string]any{"started_at": time.Unix(100, 0)})
	ds := discover(t, DiscoverOptions{Dir: reg})
	if len(ds) != 1 || ds[0].Addr != SocketPath(a) || ds[0].Record == "" || ds[0].PID != os.Getpid() {
		t.Fatalf("one daemon: %+v", ds)
	}

	b := filepath.Join(root, "b")
	startUnix(t, b, reg, map[string]any{"started_at": time.Unix(50, 0)})
	ds = discover(t, DiscoverOptions{Dir: reg})
	if len(ds) != 2 || ds[0].Addr != SocketPath(b) || ds[1].Addr != SocketPath(a) {
		t.Fatalf("two daemons, oldest first: %+v", ds)
	}
}

func TestDiscoverPrunesStaleRecords(t *testing.T) {
	root := shortTempDir(t)
	reg := filepath.Join(root, "daemons")
	live := startUnix(t, filepath.Join(root, "live"), reg, nil)

	dead, err := writeRecord(reg, Daemon{PID: deadPID(t), Mode: ModeUnix, Addr: live.Addr()})
	if err != nil {
		t.Fatal(err)
	}
	gone, err := writeRecord(reg, Daemon{PID: os.Getpid(), Mode: ModeUnix, Addr: filepath.Join(root, "gone.sock")})
	if err != nil {
		t.Fatal(err)
	}
	// Alive pid, nothing listening: not returned, but not provably stale.
	ln := filepath.Join(root, "silent.sock")
	if err := os.WriteFile(ln, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	silent, err := writeRecord(reg, Daemon{PID: os.Getpid(), Mode: ModeUnix, Addr: ln})
	if err != nil {
		t.Fatal(err)
	}

	ds := discover(t, DiscoverOptions{Dir: reg, Timeout: 200 * time.Millisecond})
	if len(ds) != 1 || ds[0].Addr != live.Addr() || ds[0].PID != os.Getpid() {
		t.Errorf("Discover = %+v, want only the live server", ds)
	}
	for _, p := range []string{dead, gone} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale record %s not pruned: %v", p, err)
		}
	}
	if _, err := os.Stat(silent); err != nil {
		t.Errorf("unanswering record with a live pid was removed: %v", err)
	}
}

func TestDiscoverUnauthorizedProbeIsAlive(t *testing.T) {
	root := shortTempDir(t)
	reg := filepath.Join(root, "daemons")
	s := startUnix(t, filepath.Join(root, "a"), "-", nil)
	if _, err := writeRecord(reg, Daemon{PID: os.Getpid(), Mode: ModeUnix, Addr: s.Addr(), TokenPath: filepath.Join(root, "nope")}); err != nil {
		t.Fatal(err)
	}
	if ds := discover(t, DiscoverOptions{Dir: reg}); len(ds) != 1 {
		t.Errorf("a 401 should still count as alive: %+v", ds)
	}
}

func TestDiscoverLegacySocketAndDuplicates(t *testing.T) {
	root := shortTempDir(t)
	reg := filepath.Join(root, "daemons")
	// The legacy default socket, without a record.
	s := startUnix(t, root, "-", map[string]any{"pid": 42, "sessions_root": "/legacy"})

	ds := discover(t, DiscoverOptions{Dir: reg, Legacy: root})
	if len(ds) != 1 || ds[0].Addr != SocketPath(root) || ds[0].Record != "" || ds[0].PID != 42 ||
		ds[0].SessionsRoot != "/legacy" || ds[0].Mode != ModeUnix || ds[0].TokenPath != TokenPath(root) {
		t.Fatalf("legacy listener: %+v", ds)
	}

	// Two records and the legacy candidate on one address collapse to the
	// newest record.
	old := Daemon{PID: os.Getpid(), Mode: ModeUnix, Addr: s.Addr(), StartedAt: time.Unix(10, 0)}
	if _, err := writeRecord(reg, old); err != nil {
		t.Fatal(err)
	}
	// A different file name for the same address: an unclean spelling.
	newer := Daemon{PID: os.Getpid(), Mode: ModeUnix, Addr: filepath.Dir(s.Addr()) + "/./" + SocketFile, StartedAt: time.Unix(20, 0)}
	if _, err := writeRecord(reg, newer); err != nil {
		t.Fatal(err)
	}
	ds = discover(t, DiscoverOptions{Dir: reg, Legacy: root})
	if len(ds) != 1 || ds[0].Record == "" || !ds[0].StartedAt.Equal(time.Unix(20, 0)) {
		t.Errorf("duplicates not collapsed to the newest record: %+v", ds)
	}
}

func TestDiscoverUsesEnvRegistry(t *testing.T) {
	root := shortTempDir(t)
	reg := filepath.Join(root, "daemons")
	t.Setenv(EnvDaemonsDir, reg)
	startUnix(t, filepath.Join(root, "x"), "", nil)
	ds, err := Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Addr != SocketPath(filepath.Join(root, "x")) {
		t.Errorf("Discover = %+v", ds)
	}
}
