package toolchain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultBuildTimeout bounds one image build and push.
const DefaultBuildTimeout = 45 * time.Minute

// Kind classifies a [BuildError] so callers can decide to fall back to the
// static harness image.
type Kind string

const (
	KindInvalid  Kind = "invalid"        // harness or spec rejected
	KindPodman   Kind = "podman-missing" // no usable podman binary
	KindKit      Kind = "kit-missing"    // acp-kit nix/ build context not found
	KindRegistry Kind = "registry"       // availability check failed
	KindBuild    Kind = "build"          // podman build failed
	KindPush     Kind = "push"           // podman push failed
	KindTimeout  Kind = "timeout"        // build exceeded its timeout
	KindStore    Kind = "store"          // recording the image failed
	KindCanceled Kind = "canceled"       // the caller's context ended
)

// Sentinels for errors.Is, one per [Kind].
var (
	ErrInvalid  = &BuildError{Kind: KindInvalid}
	ErrPodman   = &BuildError{Kind: KindPodman}
	ErrKit      = &BuildError{Kind: KindKit}
	ErrRegistry = &BuildError{Kind: KindRegistry}
	ErrBuild    = &BuildError{Kind: KindBuild}
	ErrPush     = &BuildError{Kind: KindPush}
	ErrTimeout  = &BuildError{Kind: KindTimeout}
	ErrStore    = &BuildError{Kind: KindStore}
	ErrCanceled = &BuildError{Kind: KindCanceled}
)

// BuildError is the typed error [Builder.Ensure] returns. Match it with
// errors.Is(err, toolchain.ErrBuild) etc., or errors.As for the details.
type BuildError struct {
	Kind Kind
	Ref  string // image ref, when known
	Err  error  // underlying cause
	// LogPath is the captured build log, if one was written.
	LogPath string
	// Tail is the last lines of the command output, for a one-line diagnosis.
	Tail string
}

func (e *BuildError) Error() string {
	var b strings.Builder
	b.WriteString("toolchain: " + string(e.Kind))
	if e.Ref != "" {
		b.WriteString(" " + e.Ref)
	}
	if e.Err != nil {
		b.WriteString(": " + e.Err.Error())
	}
	if e.Tail != "" {
		b.WriteString(": " + e.Tail)
	}
	if e.LogPath != "" {
		b.WriteString(" (log " + e.LogPath + ")")
	}
	return b.String()
}

func (e *BuildError) Unwrap() error { return e.Err }

// Is matches on Kind so the Err* sentinels work with errors.Is.
func (e *BuildError) Is(target error) bool {
	t, ok := target.(*BuildError)
	return ok && t.Kind == e.Kind && t.Ref == "" && t.Err == nil
}

// Result is what Ensure learned about an image.
type Result struct {
	Ref   string
	Built bool // false when the image was already available
}

// Builder makes sure the toolchain image for a harness and merged spec
// exists in the registry, building it with podman from acp-kit's nix/ context
// when it does not.
type Builder struct {
	// KitDir is an acp-kit checkout containing nix/build-image. Required.
	KitDir string
	// Podman is the podman binary (a name looked up on PATH, or a path).
	// Defaults to "podman".
	Podman string
	// Store records built and pushed images. Optional.
	Store *Store
	// Resolver says whether an image is already available. Defaults to a
	// RegistryResolver over Store, Run and Podman.
	Resolver Resolver
	// Run runs commands; defaults to ExecRunner.
	Run Runner
	// LookPath resolves the podman binary; defaults to exec.LookPath.
	LookPath func(string) (string, error)
	// Timeout bounds one build+push; defaults to DefaultBuildTimeout.
	Timeout time.Duration
	// LogDir, if set, receives one <tag>.log per build attempt.
	LogDir string
	// AcpKitVersion is part of the image key. Defaults to the contents of
	// KitDir/nix/IMAGE_VERSION.
	AcpKitVersion string

	mu       sync.Mutex
	inflight map[string]*flight
}

type flight struct {
	done chan struct{}
	res  Result
	err  error
}

func (b *Builder) run() Runner {
	if b.Run != nil {
		return b.Run
	}
	return ExecRunner
}

func (b *Builder) podman() string {
	if b.Podman != "" {
		return b.Podman
	}
	return "podman"
}

// buildHarness maps a workingman harness name to the nix/build-image one.
func buildHarness(h string) (string, error) {
	switch h {
	case "claude", "claude-code":
		return "claude", nil
	case "codex":
		return "codex", nil
	}
	return "", &BuildError{Kind: KindInvalid, Err: fmt.Errorf("unsupported harness %q (want claude-code or codex)", h)}
}

// Version returns the acp-kit version that goes into the image key.
func (b *Builder) Version() (string, error) {
	if b.AcpKitVersion != "" {
		return b.AcpKitVersion, nil
	}
	data, err := os.ReadFile(filepath.Join(b.KitDir, "nix", "IMAGE_VERSION"))
	if err != nil {
		return "", &BuildError{Kind: KindKit, Err: fmt.Errorf("acp-kit dir %q: %w", b.KitDir, err)}
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", &BuildError{Kind: KindKit, Err: fmt.Errorf("%s/nix/IMAGE_VERSION is empty", b.KitDir)}
	}
	return v, nil
}

// Key returns the image ref Ensure would use for harness and merged.
func (b *Builder) Key(harness string, merged Spec) (string, error) {
	if _, err := buildHarness(harness); err != nil {
		return "", err
	}
	v, err := b.Version()
	if err != nil {
		return "", err
	}
	ref, err := ImageKey(harness, merged, v)
	if err != nil {
		return "", &BuildError{Kind: KindInvalid, Err: err}
	}
	return ref, nil
}

// Ensure returns once the image for harness and merged is in the registry,
// building and pushing it if needed. Concurrent calls for the same image share
// one build; each waits under its own ctx. Errors are *BuildError.
func (b *Builder) Ensure(ctx context.Context, harness string, merged Spec) (Result, error) {
	ref, err := b.Key(harness, merged)
	if err != nil {
		return Result{}, err
	}

	b.mu.Lock()
	if b.inflight == nil {
		b.inflight = map[string]*flight{}
	}
	f, waiting := b.inflight[ref]
	if !waiting {
		f = &flight{done: make(chan struct{})}
		b.inflight[ref] = f
	}
	b.mu.Unlock()

	if !waiting {
		// The build outlives any one caller: a canceled leader must not
		// fail the callers waiting on it.
		go func() {
			f.res, f.err = b.ensure(context.WithoutCancel(ctx), harness, merged, ref)
			b.mu.Lock()
			delete(b.inflight, ref)
			b.mu.Unlock()
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		return f.res, f.err
	case <-ctx.Done():
		return Result{}, &BuildError{Kind: KindCanceled, Ref: ref, Err: ctx.Err()}
	}
}

func (b *Builder) ensure(ctx context.Context, harness string, merged Spec, ref string) (Result, error) {
	timeout := b.Timeout
	if timeout <= 0 {
		timeout = DefaultBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	podman, err := b.resolvePodman()
	if err != nil {
		return Result{}, err
	}
	res := b.Resolver
	if res == nil {
		res = &RegistryResolver{Store: b.Store, Run: b.run(), Podman: podman}
	}
	ok, err := res.IsAvailable(ctx, ref)
	if err != nil {
		return Result{}, b.wrap(ctx, KindRegistry, ref, err, nil, "")
	}
	if ok {
		return Result{Ref: ref}, nil
	}

	script := filepath.Join(b.KitDir, "nix", "build-image")
	if _, err := os.Stat(script); err != nil {
		return Result{}, &BuildError{Kind: KindKit, Ref: ref, Err: fmt.Errorf("%s: %w", script, err)}
	}
	bh, _ := buildHarness(harness)
	args := []string{script, "--harness", bh, "--tag", ref, "--container", podman}
	if merged.Nixpkgs != "" {
		args = append(args, "--nixpkgs", merged.Nixpkgs)
	}
	if len(merged.Packages) > 0 {
		args = append(args, "--packages", strings.Join(normalize(merged.Packages), " "))
	}
	log := b.newLog(ref)
	out, err := b.run()(ctx, "bash", args...)
	log.write("build", "bash "+strings.Join(args, " "), out, err)
	if err != nil {
		return Result{}, b.wrap(ctx, KindBuild, ref, err, out, log.path)
	}
	if b.Store != nil {
		if err := b.Store.Record(ref, false); err != nil {
			return Result{}, &BuildError{Kind: KindStore, Ref: ref, Err: err, LogPath: log.path}
		}
	}

	out, err = b.run()(ctx, podman, "push", ref)
	log.write("push", podman+" push "+ref, out, err)
	if err != nil {
		return Result{}, b.wrap(ctx, KindPush, ref, err, out, log.path)
	}
	if b.Store != nil {
		if err := b.Store.Record(ref, true); err != nil {
			return Result{}, &BuildError{Kind: KindStore, Ref: ref, Err: err, LogPath: log.path}
		}
	}
	return Result{Ref: ref, Built: true}, nil
}

func (b *Builder) resolvePodman() (string, error) {
	look := b.LookPath
	if look == nil {
		look = exec.LookPath
	}
	p, err := look(b.podman())
	if err != nil {
		return "", &BuildError{Kind: KindPodman, Err: fmt.Errorf("podman %q not found (set the podman path): %w", b.podman(), err)}
	}
	return p, nil
}

// wrap turns a failure into a BuildError, reporting timeout and cancellation
// as such rather than as the killed command's exit status.
func (b *Builder) wrap(ctx context.Context, kind Kind, ref string, err error, out []byte, logPath string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			kind = KindTimeout
		} else {
			kind = KindCanceled
		}
		err = ctxErr
	}
	return &BuildError{Kind: kind, Ref: ref, Err: err, LogPath: logPath, Tail: tail(out, 5)}
}

func tail(out []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " | "))
}

type buildLog struct{ path string }

func (b *Builder) newLog(ref string) *buildLog {
	if b.LogDir == "" {
		return &buildLog{}
	}
	if err := os.MkdirAll(b.LogDir, 0o755); err != nil {
		return &buildLog{}
	}
	tag := ref[strings.LastIndex(ref, ":")+1:]
	repo := ref[strings.LastIndex(ref, "/")+1 : strings.LastIndex(ref, ":")]
	return &buildLog{path: filepath.Join(b.LogDir, repo+"-"+tag+".log")}
}

// write appends one step's command and output to the log. Failures to log
// are ignored: diagnostics must not fail a build.
func (l *buildLog) write(step, cmd string, out []byte, err error) {
	if l.path == "" {
		return
	}
	f, ferr := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	status := "ok"
	if err != nil {
		status = "error: " + err.Error()
	}
	fmt.Fprintf(f, "== %s %s [%s] %s\n%s\n", time.Now().UTC().Format(time.RFC3339), step, status, cmd, out)
}
