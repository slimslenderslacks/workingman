package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/toolchain"
)

const toolchainUsage = `usage: orch toolchain key   [flags] [repo-dir...]  print the image ref for the repos' merged toolchain files
       orch toolchain show  [flags] [repo-dir...]  print the merged spec, the ref, and whether the image is available
       orch toolchain build [flags] [repo-dir...]  ensure the image exists: build with podman and push it if it does not
       orch toolchain add   [--repo dir] attr...   record packages in the repo's toolchain file (see orch toolchain add -h)

The repo dirs are the repos of a workspace (default: the current directory).
Their .workingman-toolchain.yaml files are merged, as the daemon does.

flags:
  --harness h     claude-code (default) or codex
  --acp-kit dir   acp-kit checkout with nix/build-image (default $WORKINGMAN_ACP_KIT)
  --podman bin    podman binary (default $WORKINGMAN_PODMAN, else podman on PATH)
  --store dir     image store and build logs (default ~/.workingman/toolchain)
  --timeout d     build timeout (build only; default 45m)
`

// runToolchain implements `orch toolchain key|show|build`. Returns the exit code.
func runToolchain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, toolchainUsage)
		return 2
	}
	sub := args[0]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, toolchainUsage)
		return 0
	case "add":
		return runToolchainAdd(args[1:], stdout, stderr)
	case "key", "show", "build":
	default:
		fmt.Fprintf(stderr, "orch toolchain: unknown subcommand %q\n\n%s", sub, toolchainUsage)
		return 2
	}
	fs := flag.NewFlagSet("orch toolchain "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	harness := fs.String("harness", "claude-code", "harness: claude-code or codex")
	kit := fs.String("acp-kit", os.Getenv("WORKINGMAN_ACP_KIT"), "acp-kit checkout")
	podman := fs.String("podman", os.Getenv("WORKINGMAN_PODMAN"), "podman binary")
	storeDir := fs.String("store", "", "image store directory")
	timeout := fs.Duration("timeout", toolchain.DefaultBuildTimeout, "build timeout")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, toolchainUsage)
			return 0
		}
		fmt.Fprint(stderr, flagErrorMessage(fs, args[1:], err))
		return 2
	}
	repos := fs.Args()
	if len(repos) == 0 {
		repos = []string{"."}
	}
	if *storeDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(stderr, "orch toolchain: %v\n", err)
			return 1
		}
		*storeDir = filepath.Join(home, ".workingman", "toolchain")
	}
	if *kit == "" {
		fmt.Fprintln(stderr, "orch toolchain: --acp-kit (or $WORKINGMAN_ACP_KIT) is required")
		return 2
	}

	var specs []toolchain.Spec
	for _, r := range repos {
		s, err := toolchain.Load(r)
		if err != nil {
			fmt.Fprintf(stderr, "orch toolchain: %v\n", err)
			return 1
		}
		specs = append(specs, s)
	}
	merged, err := toolchain.Merge(specs...)
	if err != nil {
		fmt.Fprintf(stderr, "orch toolchain: %v\n", err)
		return 1
	}

	store := &toolchain.Store{Dir: *storeDir}
	b := &toolchain.Builder{
		KitDir:  *kit,
		Podman:  *podman,
		Store:   store,
		Timeout: *timeout,
		LogDir:  filepath.Join(*storeDir, "logs"),
	}
	ref, err := b.Key(*harness, merged)
	if err != nil {
		fmt.Fprintf(stderr, "orch toolchain: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch sub {
	case "key":
		fmt.Fprintln(stdout, ref)
	case "show":
		fmt.Fprintf(stdout, "nixpkgs: %s\npackages: %s\nref: %s\n", orNone(merged.Nixpkgs), orNone(strings.Join(merged.Packages, " ")), ref)
		avail, err := (&toolchain.RegistryResolver{Store: store, Podman: *podman}).IsAvailable(ctx, ref)
		switch {
		case err != nil:
			fmt.Fprintf(stdout, "available: unknown (%v)\n", err)
		case avail:
			fmt.Fprintln(stdout, "available: yes")
		default:
			fmt.Fprintln(stdout, "available: no (run `orch toolchain build`)")
		}
	case "build":
		res, err := b.Ensure(ctx, *harness, merged)
		if err != nil {
			fmt.Fprintf(stderr, "orch toolchain: %v\n", err)
			var be *toolchain.BuildError
			if errors.As(err, &be) && be.LogPath != "" {
				fmt.Fprintf(stderr, "orch toolchain: build log: %s\n", be.LogPath)
			}
			return 1
		}
		if res.Built {
			fmt.Fprintf(stdout, "built and pushed %s\n", res.Ref)
		} else {
			fmt.Fprintf(stdout, "already available: %s\n", res.Ref)
		}
	}
	return 0
}

const undefinedFlagPrefix = "flag provided but not defined: -"

// flagErrorMessage renders a flag parse error for stderr: the flag as the user
// typed it, a "did you mean" suggestion when an undefined flag is close to a
// defined one, and the toolchain usage in place of Go's default flag dump.
func flagErrorMessage(fs *flag.FlagSet, args []string, err error) string {
	msg := err.Error()
	name, ok := strings.CutPrefix(msg, undefinedFlagPrefix)
	if !ok {
		return fmt.Sprintf("orch toolchain: %s\n\n%s", msg, toolchainUsage)
	}
	typed := "--" + name
	for _, a := range args {
		if a == "--" {
			break
		}
		if n, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); strings.HasPrefix(a, "-") && n == name {
			typed, _, _ = strings.Cut(a, "=")
			break
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "orch toolchain: unknown flag %s", typed)
	if best := closestFlag(fs, name); best != "" {
		fmt.Fprintf(&b, " (did you mean --%s?)", best)
	}
	fmt.Fprintf(&b, "\n\n%s", toolchainUsage)
	return b.String()
}

// closestFlag returns the defined flag nearest to name by edit distance, or ""
// when none is near enough to be a plausible typo.
func closestFlag(fs *flag.FlagSet, name string) string {
	best, bestDist := "", 0
	fs.VisitAll(func(f *flag.Flag) {
		d := editDistance(name, f.Name)
		if best == "" || d < bestDist {
			best, bestDist = f.Name, d
		}
	})
	limit := (len(name) + 2) / 3 // allow ~1 edit per 3 chars, at least 1
	if limit < 1 {
		limit = 1
	}
	if bestDist > limit {
		return ""
	}
	return best
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
