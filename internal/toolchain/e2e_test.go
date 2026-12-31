package toolchain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakePodman stands in for podman and the nix/build-image script: it keeps a
// fake registry and logs every command, so the whole resolution path (load,
// merge, key, registry check, build, push) runs without a network.
type fakePodman struct {
	mu       sync.Mutex
	registry map[string]bool
	cmds     []string
	failOn   string // "inspect", "build" or "push": that step fails
}

func newFakePodman() *fakePodman { return &fakePodman{registry: map[string]bool{}} }

func (f *fakePodman) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, name+" "+strings.Join(args, " "))
	switch {
	case name == "bash": // nix/build-image --tag <ref> ...
		if f.failOn == "build" {
			return []byte("nix: attribute 'nope' missing"), errors.New("exit status 1")
		}
		return []byte("built"), nil
	case len(args) >= 3 && args[0] == "manifest" && args[1] == "inspect":
		if f.failOn == "inspect" {
			return []byte("unauthorized: authentication required"), errors.New("exit status 125")
		}
		if f.registry[args[2]] {
			return []byte("{}"), nil
		}
		return []byte("Error: manifest unknown"), errors.New("exit status 125")
	case len(args) == 2 && args[0] == "push":
		if f.failOn == "push" {
			return []byte("denied: requested access to the resource is denied"), errors.New("exit status 125")
		}
		f.registry[args[1]] = true
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s %v", name, args)
}

func (f *fakePodman) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.cmds {
		if strings.Contains(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakePodman) reset() { f.mu.Lock(); f.cmds = nil; f.mu.Unlock() }

// e2eEnv is a workspace of repos, an acp-kit checkout and a daemon-side store.
type e2eEnv struct {
	t     *testing.T
	repos []string
	kit   string
	store string
	pod   *fakePodman
}

func newE2EEnv(t *testing.T, files ...string) *e2eEnv {
	t.Helper()
	e := &e2eEnv{t: t, kit: testKit(t), store: t.TempDir(), pod: newFakePodman()}
	root := t.TempDir()
	for i, content := range files {
		dir := filepath.Join(root, fmt.Sprintf("repo%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		e.repos = append(e.repos, dir)
	}
	return e
}

func (e *e2eEnv) setFile(i int, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.repos[i], FileName), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// resolve is a daemon launch: a fresh Builder (as after a daemon restart) over
// the same store, fed by the merged toolchain files of the repos.
func (e *e2eEnv) resolve(harness string) (Result, error) {
	e.t.Helper()
	var specs []Spec
	for _, dir := range e.repos {
		s, err := Load(dir)
		if err != nil {
			e.t.Fatal(err)
		}
		specs = append(specs, s)
	}
	merged, err := Merge(specs...)
	if err != nil {
		e.t.Fatal(err)
	}
	b := &Builder{
		KitDir:   e.kit,
		Podman:   "podman",
		Run:      e.pod.run,
		LookPath: func(s string) (string, error) { return "/nix/bin/" + s, nil },
		Store:    &Store{Dir: e.store},
		LogDir:   filepath.Join(e.store, "logs"),
	}
	return b.Ensure(context.Background(), harness, merged)
}

// launchImage mirrors the runner's fallback: the toolchain image, or the
// static one when resolution fails.
func launchImage(res Result, err error, static string) string {
	if err != nil || strings.TrimSpace(res.Ref) == "" {
		return static
	}
	return res.Ref
}

func TestE2EColdBuildThenWarmHit(t *testing.T) {
	e := newE2EEnv(t, "packages: [go, ripgrep]\n", "nixpkgs: nixos-25.11\npackages: [jq, go]\n")

	res, err := e.resolve("claude-code")
	if err != nil || !res.Built {
		t.Fatalf("cold: %+v %v", res, err)
	}
	if !strings.HasPrefix(res.Ref, "docker.io/slimslenderslacks/toolchain-claude-code:") {
		t.Errorf("ref %q", res.Ref)
	}
	if e.pod.count("nix/build-image") != 1 || e.pod.count("push "+res.Ref) != 1 {
		t.Errorf("cold commands: %v", e.pod.cmds)
	}
	build := e.pod.cmds[1]
	for _, want := range []string{"--harness claude", "--nixpkgs nixos-25.11", "--packages go jq ripgrep", "--tag " + res.Ref} {
		if !strings.Contains(build, want) {
			t.Errorf("build %q missing %q", build, want)
		}
	}
	if !e.pod.registry[res.Ref] {
		t.Error("image not in the fake registry")
	}

	// Warm: a new Builder, the local store knows the image is pushed, so
	// neither the registry nor podman is touched.
	e.pod.reset()
	again, err := e.resolve("claude-code")
	if err != nil || again.Built || again.Ref != res.Ref {
		t.Fatalf("warm: %+v %v", again, err)
	}
	if len(e.pod.cmds) != 0 {
		t.Errorf("warm hit ran %v", e.pod.cmds)
	}

	// Lost local store: the registry check finds it, still no rebuild.
	e.store = t.TempDir()
	e.pod.reset()
	found, err := e.resolve("claude-code")
	if err != nil || found.Built || found.Ref != res.Ref {
		t.Fatalf("registry hit: %+v %v", found, err)
	}
	if e.pod.count("manifest inspect") != 1 || e.pod.count("nix/build-image") != 0 {
		t.Errorf("registry hit ran %v", e.pod.cmds)
	}
}

func TestE2EChangedPackageChangesTag(t *testing.T) {
	e := newE2EEnv(t, "packages: [go]\n", "")
	first, err := e.resolve("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	// An agent records a package (orch toolchain add) in one repo.
	if err := AppendPackages(e.repos[1], "ripgrep"); err != nil {
		t.Fatal(err)
	}
	e.pod.reset()
	second, err := e.resolve("claude-code")
	if err != nil || !second.Built {
		t.Fatalf("%+v %v", second, err)
	}
	if second.Ref == first.Ref {
		t.Errorf("tag did not change: %s", second.Ref)
	}
	if e.pod.count("nix/build-image") != 1 {
		t.Errorf("want one rebuild, got %v", e.pod.cmds)
	}
	// The old image stays valid for a repo state that goes back to it.
	e.setFile(1, "")
	e.pod.reset()
	back, err := e.resolve("claude-code")
	if err != nil || back.Built || back.Ref != first.Ref {
		t.Fatalf("revert: %+v %v", back, err)
	}
}

func TestE2EPackageOrderAndCommentsDoNotChangeTag(t *testing.T) {
	e := newE2EEnv(t, "packages: [go, jq]\n")
	first, _ := e.resolve("claude-code")
	e.setFile(0, "# reordered\npackages:\n  - jq\n  - go\n  - jq\n")
	e.pod.reset()
	second, err := e.resolve("claude-code")
	if err != nil || second.Built || second.Ref != first.Ref {
		t.Fatalf("%+v %v", second, err)
	}
}

func TestE2EChangedHarnessChangesTag(t *testing.T) {
	e := newE2EEnv(t, "packages: [go]\n")
	claude, err := e.resolve("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	codex, err := e.resolve("codex")
	if err != nil || !codex.Built {
		t.Fatalf("%+v %v", codex, err)
	}
	if codex.Ref == claude.Ref || !strings.Contains(codex.Ref, "/toolchain-codex:") {
		t.Errorf("claude %s codex %s", claude.Ref, codex.Ref)
	}
	if !strings.Contains(e.pod.cmds[len(e.pod.cmds)-2], "--harness codex") {
		t.Errorf("codex build: %v", e.pod.cmds)
	}
}

func TestE2EChangedAcpKitVersionChangesTag(t *testing.T) {
	e := newE2EEnv(t, "packages: [go]\n")
	first, _ := e.resolve("claude-code")
	if err := os.WriteFile(filepath.Join(e.kit, "nix", "IMAGE_VERSION"), []byte("0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := e.resolve("claude-code")
	if err != nil || !second.Built || second.Ref == first.Ref {
		t.Fatalf("%+v %v (first %s)", second, err, first.Ref)
	}
}

func TestE2ENoToolchainFileBuildsBaseImage(t *testing.T) {
	e := newE2EEnv(t, "", "")
	res, err := e.resolve("claude-code")
	if err != nil || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	if build := e.pod.cmds[1]; strings.Contains(build, "--packages") || strings.Contains(build, "--nixpkgs") {
		t.Errorf("base build should pass no packages or pin: %q", build)
	}
}

func TestE2EFailureFallsBackToStaticImage(t *testing.T) {
	const static = "slimslenderslacks/claude-code-acp:0.90.0"
	cases := []struct {
		failOn string
		want   error
	}{
		{"inspect", ErrRegistry},
		{"build", ErrBuild},
		{"push", ErrPush},
	}
	for _, c := range cases {
		t.Run(c.failOn, func(t *testing.T) {
			e := newE2EEnv(t, "packages: [go]\n")
			e.pod.failOn = c.failOn
			res, err := e.resolve("claude-code")
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if got := launchImage(res, err, static); got != static {
				t.Errorf("launch image %q, want the static %q", got, static)
			}
			// A failed build is not remembered as pushed: the next launch
			// retries instead of handing sbx an image it cannot pull.
			ref, _ := (&Builder{KitDir: e.kit}).Key("claude-code", Spec{Packages: []string{"go"}})
			if pushed, _ := (&Store{Dir: e.store}).Pushed(ref); pushed {
				t.Error("failed resolution recorded as pushed")
			}
			e.pod.failOn = ""
			if res, err = e.resolve("claude-code"); err != nil || launchImage(res, err, static) != ref {
				t.Fatalf("retry: %+v %v", res, err)
			}
		})
	}
}

func TestE2EMissingPodmanFallsBack(t *testing.T) {
	e := newE2EEnv(t, "packages: [go]\n")
	b := &Builder{KitDir: e.kit, Run: e.pod.run, LookPath: func(string) (string, error) { return "", errors.New("not found") }}
	res, err := b.Ensure(context.Background(), "claude-code", Spec{Packages: []string{"go"}})
	if !errors.Is(err, ErrPodman) || launchImage(res, err, "static") != "static" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestE2EPinConflictAcrossRepos(t *testing.T) {
	e := newE2EEnv(t, "nixpkgs: nixos-24.11\n", "nixpkgs: nixos-25.11\n")
	var specs []Spec
	for _, dir := range e.repos {
		s, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		specs = append(specs, s)
	}
	if _, err := Merge(specs...); !errors.Is(err, ErrPinConflict) {
		t.Fatalf("err = %v", err)
	}
}
