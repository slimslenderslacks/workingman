package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testKit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "nix"), 0o755)
	os.WriteFile(filepath.Join(dir, "nix", "IMAGE_VERSION"), []byte("0.1.0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "nix", "build-image"), []byte("#!/bin/sh\n"), 0o755)
	return dir
}

type recRun struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(name string, args []string) ([]byte, error)
}

func (r *recRun) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{name}, args...))
	r.mu.Unlock()
	if r.fn != nil {
		return r.fn(name, args)
	}
	return nil, nil
}

type fakeResolver struct {
	ok  bool
	err error
}

func (f fakeResolver) IsAvailable(context.Context, string) (bool, error) { return f.ok, f.err }

func newTestBuilder(t *testing.T, r *recRun) *Builder {
	return &Builder{
		KitDir:   testKit(t),
		Podman:   "podman",
		Run:      r.run,
		LookPath: func(s string) (string, error) { return "/nix/bin/" + s, nil },
		Resolver: fakeResolver{},
		Store:    &Store{Dir: t.TempDir()},
		LogDir:   t.TempDir(),
	}
}

var spec = Spec{Nixpkgs: "nixos-25.11", Packages: []string{"ripgrep", "go"}}

func TestEnsureAlreadyAvailable(t *testing.T) {
	r := &recRun{}
	b := newTestBuilder(t, r)
	b.Resolver = fakeResolver{ok: true}
	res, err := b.Ensure(context.Background(), "claude-code", spec)
	if err != nil || res.Built || res.Ref == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("ran %v", r.calls)
	}
}

func TestEnsureBuildsAndPushes(t *testing.T) {
	r := &recRun{fn: func(string, []string) ([]byte, error) { return []byte("output"), nil }}
	b := newTestBuilder(t, r)
	res, err := b.Ensure(context.Background(), "claude-code", spec)
	if err != nil || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	if len(r.calls) != 2 {
		t.Fatalf("calls %v", r.calls)
	}
	build := strings.Join(r.calls[0], " ")
	for _, want := range []string{"bash ", "nix/build-image", "--harness claude", "--tag " + res.Ref, "--container /nix/bin/podman", "--nixpkgs nixos-25.11", "--packages go ripgrep"} {
		if !strings.Contains(build, want) {
			t.Errorf("build %q missing %q", build, want)
		}
	}
	if got := strings.Join(r.calls[1], " "); got != "/nix/bin/podman push "+res.Ref {
		t.Errorf("push %q", got)
	}
	if p, _ := b.Store.Pushed(res.Ref); !p {
		t.Error("not recorded as pushed")
	}
	logs, _ := filepath.Glob(filepath.Join(b.LogDir, "*.log"))
	if len(logs) != 1 {
		t.Fatalf("logs %v", logs)
	}
	if data, _ := os.ReadFile(logs[0]); !strings.Contains(string(data), "output") {
		t.Error("log lacks output")
	}
}

func TestEnsureBuildFailure(t *testing.T) {
	r := &recRun{fn: func(string, []string) ([]byte, error) { return []byte("a\nb\nboom"), errors.New("exit 1") }}
	b := newTestBuilder(t, r)
	_, err := b.Ensure(context.Background(), "codex", Spec{})
	if !errors.Is(err, ErrBuild) || errors.Is(err, ErrPush) {
		t.Fatal(err)
	}
	var be *BuildError
	if !errors.As(err, &be) || !strings.Contains(be.Tail, "boom") || be.LogPath == "" {
		t.Fatalf("%+v", be)
	}
	if len(r.calls) != 1 {
		t.Error("push attempted after failed build")
	}
}

func TestEnsurePushFailureKeepsLocalRecord(t *testing.T) {
	r := &recRun{fn: func(name string, args []string) ([]byte, error) {
		if len(args) > 0 && args[0] == "push" {
			return []byte("denied"), errors.New("exit 125")
		}
		return nil, nil
	}}
	b := newTestBuilder(t, r)
	_, err := b.Ensure(context.Background(), "codex", spec)
	if !errors.Is(err, ErrPush) {
		t.Fatal(err)
	}
	ref, _ := b.Key("codex", spec)
	if e, ok, _ := b.Store.Lookup(ref); !ok || e.Pushed {
		t.Errorf("entry %+v ok=%v", e, ok)
	}
}

func TestEnsureErrors(t *testing.T) {
	b := newTestBuilder(t, &recRun{})
	if _, err := b.Ensure(context.Background(), "gemini", spec); !errors.Is(err, ErrInvalid) {
		t.Errorf("harness: %v", err)
	}
	if _, err := b.Ensure(context.Background(), "codex", Spec{Packages: []string{"a b"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("spec: %v", err)
	}
	b.LookPath = func(string) (string, error) { return "", errors.New("nope") }
	if _, err := b.Ensure(context.Background(), "codex", spec); !errors.Is(err, ErrPodman) {
		t.Errorf("podman: %v", err)
	}
	b = newTestBuilder(t, &recRun{})
	b.KitDir = t.TempDir()
	if _, err := b.Ensure(context.Background(), "codex", spec); !errors.Is(err, ErrKit) {
		t.Errorf("kit: %v", err)
	}
	b = newTestBuilder(t, &recRun{})
	b.Resolver = fakeResolver{err: errors.New("network")}
	if _, err := b.Ensure(context.Background(), "codex", spec); !errors.Is(err, ErrRegistry) {
		t.Errorf("registry: %v", err)
	}
}

func TestEnsureTimeout(t *testing.T) {
	r := &recRun{}
	b := newTestBuilder(t, r)
	b.Timeout = 20 * time.Millisecond
	r2 := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return []byte("partial"), errors.New("signal: killed")
	}
	b.Run = r2
	_, err := b.Ensure(context.Background(), "codex", spec)
	if !errors.Is(err, ErrTimeout) {
		t.Fatal(err)
	}
}

func TestEnsureSingleFlight(t *testing.T) {
	var builds atomic.Int32
	release := make(chan struct{})
	r := &recRun{fn: func(name string, args []string) ([]byte, error) {
		if name == "bash" {
			builds.Add(1)
			<-release
		}
		return nil, nil
	}}
	b := newTestBuilder(t, r)
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := b.Ensure(context.Background(), "claude-code", spec)
			errs <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d builds", n)
	}
}

func TestEnsureWaiterCancelDoesNotStopBuild(t *testing.T) {
	release := make(chan struct{})
	r := &recRun{fn: func(name string, args []string) ([]byte, error) {
		if name == "bash" {
			<-release
		}
		return nil, nil
	}}
	b := newTestBuilder(t, r)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(ctx, "codex", spec); done <- err }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; !errors.Is(err, ErrCanceled) {
		t.Fatal(err)
	}
	close(release)
	// A later call joins the still-running build and succeeds.
	if _, err := b.Ensure(context.Background(), "codex", spec); err != nil {
		t.Fatal(err)
	}
}
