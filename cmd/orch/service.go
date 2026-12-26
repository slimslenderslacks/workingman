package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"

	"github.com/slimslenderslacks/work/internal/service"
)

const serviceUsage = `usage: orch service status
       orch service uninstall

The daemon runs under launchd as the Homebrew service:

  brew services start workingman

which runs workingman-service: one foreground process that owns the private
ssh-agent, post-office and ` + "`orch daemon`" + ` (in a checkout, run scripts/service.sh).
Attach with ` + "`orch tui`" + `. See docs/how-to/run-as-service.md.

"orch service install" is retired. status reports whether the brew service
and a com.workingman.orch LaunchAgent left by an older install are loaded;
uninstall removes that leftover agent, which would run a second daemon
without the private ssh-agent.
`

const serviceInstallRetired = `orch service install: retired. Run the daemon with
  brew services start workingman
(workingman-service: the private ssh-agent, post-office and orch daemon in
one launchd job), or scripts/service.sh in a checkout. Daemon flags it does not
set go after scripts/service.sh. See docs/how-to/run-as-service.md.
`

// launchctlFn runs launchctl; tests replace it.
type launchctlFn func(args ...string) ([]byte, error)

func realLaunchctl(args ...string) ([]byte, error) {
	return exec.Command("launchctl", args...).CombinedOutput()
}

func runService(args []string, stdout, stderr io.Writer) int {
	return serviceMain(args, stdout, stderr, runtime.GOOS, os.UserHomeDir, os.Getuid(), realLaunchctl)
}

func serviceMain(args []string, stdout, stderr io.Writer, goos string, homeFn func() (string, error),
	uid int, lctl launchctlFn) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, serviceUsage)
		return 2
	}
	if args[0] == "install" {
		fmt.Fprint(stderr, serviceInstallRetired)
		return 2
	}
	if goos != "darwin" {
		fmt.Fprintln(stderr, "orch service: only supported on macOS (launchd)")
		return 1
	}
	home, err := homeFn()
	if err != nil {
		fmt.Fprintf(stderr, "orch service: %v\n", err)
		return 1
	}
	domain := "gui/" + strconv.Itoa(uid)
	plist := service.PlistPath(home)
	switch args[0] {
	case "uninstall":
		_, _ = lctl("bootout", domain+"/"+service.Label) // not loaded is fine
		if err := os.Remove(plist); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "orch service: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "uninstalled", plist)
		return 0
	case "status":
		brewLabel := ""
		for _, l := range service.BrewLabels {
			if _, err := lctl("print", domain+"/"+l); err == nil {
				brewLabel = l
				break
			}
		}
		if brewLabel != "" {
			fmt.Fprintf(stdout, "brew service:  %s (loaded; brew services info workingman)\n", brewLabel)
		} else {
			fmt.Fprintln(stdout, "brew service:  not loaded (brew services start workingman)")
		}
		_, statErr := os.Stat(plist)
		_, legacyErr := lctl("print", domain+"/"+service.Label)
		legacy := statErr == nil || legacyErr == nil
		fmt.Fprintf(stdout, "legacy agent:  %s (installed: %t, loaded: %t)\n", plist, statErr == nil, legacyErr == nil)
		if legacy {
			fmt.Fprintln(stdout, "The legacy agent runs a second daemon without the private ssh-agent; remove it with `orch service uninstall`.")
			return 3
		}
		if brewLabel == "" {
			return 3
		}
		return 0
	}
	fmt.Fprint(stderr, serviceUsage)
	return 2
}
