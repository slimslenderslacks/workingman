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
	fs.SetOutput(stderr)
	harness := fs.String("harness", "claude-code", "harness: claude-code or codex")
	kit := fs.String("acp-kit", os.Getenv("WORKINGMAN_ACP_KIT"), "acp-kit checkout")
	podman := fs.String("podman", os.Getenv("WORKINGMAN_PODMAN"), "podman binary")
	storeDir := fs.String("store", "", "image store directory")
	timeout := fs.Duration("timeout", toolchain.DefaultBuildTimeout, "build timeout")
	if err := fs.Parse(args[1:]); err != nil {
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

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
