package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/slimslenderslacks/work/internal/toolchain"
)

const toolchainAddUsage = `usage: orch toolchain add [--repo dir] attr...

Adds nixpkgs attributes to the packages of dir's .workingman-toolchain.yaml
(default: the current directory), creating the file if needed. The list stays
sorted and deduplicated, and comments are kept. Commit the file with your work:
the next launch's toolchain image is built from it.
`

// runToolchainAdd implements `orch toolchain add`. Returns the exit code.
func runToolchainAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("orch toolchain add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, toolchainAddUsage) }
	repo := fs.String("repo", ".", "repo directory holding the toolchain file")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	attrs := fs.Args()
	if len(attrs) == 0 {
		fmt.Fprint(stderr, toolchainAddUsage)
		return 2
	}
	if err := toolchain.AppendPackages(*repo, attrs...); err != nil {
		fmt.Fprintf(stderr, "orch toolchain add: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "recorded %v in %s\n", attrs, toolchain.FileName)
	return 0
}
