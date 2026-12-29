package toolchain

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Runner runs a command and returns its combined output. It is injected so
// tests never touch the network or a real podman.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Resolver says whether an image can be pulled by the sandbox.
type Resolver interface {
	IsAvailable(ctx context.Context, ref string) (bool, error)
}

// RegistryResolver checks the local Store first, then the registry with
// `podman manifest inspect`. Only pushed images count as available from the
// store; an image that is merely built locally is not pullable by sbx.
type RegistryResolver struct {
	Store *Store // optional
	Run   Runner // defaults to ExecRunner
	// Podman is the podman binary; defaults to "podman".
	Podman string
}

var _ Resolver = (*RegistryResolver)(nil)

// notFoundMarkers are substrings podman prints when the manifest is absent,
// as opposed to the registry being unreachable or auth failing.
var notFoundMarkers = []string{"manifest unknown", "name unknown", "not found", "no such manifest"}

// IsAvailable reports whether ref is in the registry. A missing manifest is
// (false, nil); any other failure is an error so callers don't rebuild on a
// flaky network without knowing. A registry hit is recorded in the store.
func (r *RegistryResolver) IsAvailable(ctx context.Context, ref string) (bool, error) {
	if r.Store != nil {
		pushed, err := r.Store.Pushed(ref)
		if err != nil {
			return false, err
		}
		if pushed {
			return true, nil
		}
	}
	run := r.Run
	if run == nil {
		run = ExecRunner
	}
	podman := r.Podman
	if podman == "" {
		podman = "podman"
	}
	out, err := run(ctx, podman, "manifest", "inspect", ref)
	if err == nil {
		if r.Store != nil {
			if err := r.Store.Record(ref, true); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	low := strings.ToLower(string(out))
	for _, m := range notFoundMarkers {
		if strings.Contains(low, m) {
			return false, nil
		}
	}
	return false, fmt.Errorf("toolchain: podman manifest inspect %s: %w: %s", ref, err, strings.TrimSpace(string(out)))
}
