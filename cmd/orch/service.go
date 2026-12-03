package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/slimslenderslacks/work/internal/service"
)

const serviceUsage = `usage: orch service install --root <dir> [--root <dir>...] [--log-dir <dir>] [--no-require-ac] [-- <daemon flags>]
       orch service uninstall
       orch service status

Runs the daemon headless in the background as a launchd LaunchAgent (macOS).
The agent starts with --require-ac: while on battery the daemon pauses new
work and cron firings (recorded as missed) and resumes on AC. Flags after "--"
are passed to the daemon verbatim. launchd does not pass the shell's
environment on, so the LLM proxy settings in it (WORKINGMAN_LLM_PROXY,
WORKINGMAN_LLM_PROXY_*, WORKINGMAN_CAPSULE_*) are written into the plist as
the matching flags, unless that flag is already given after "--".
`

// launchctlFn runs launchctl; tests replace it.
type launchctlFn func(args ...string) ([]byte, error)

func realLaunchctl(args ...string) ([]byte, error) {
	return exec.Command("launchctl", args...).CombinedOutput()
}

func runService(args []string, stdout, stderr io.Writer) int {
	return serviceMain(args, stdout, stderr, runtime.GOOS, os.UserHomeDir, os.Executable, os.Getuid(), realLaunchctl)
}

func serviceMain(args []string, stdout, stderr io.Writer, goos string, homeFn func() (string, error),
	exeFn func() (string, error), uid int, lctl launchctlFn) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, serviceUsage)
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
	case "install":
		return serviceInstall(args[1:], stdout, stderr, home, plist, domain, exeFn, lctl)
	case "uninstall":
		_, _ = lctl("bootout", domain+"/"+service.Label) // not loaded is fine
		if err := os.Remove(plist); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "orch service: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "uninstalled", plist)
		return 0
	case "status":
		_, statErr := os.Stat(plist)
		installed := statErr == nil
		out, lerr := lctl("print", domain+"/"+service.Label)
		loaded := lerr == nil
		fmt.Fprintf(stdout, "plist:   %s (installed: %t)\nloaded:  %t\n", plist, installed, loaded)
		if loaded {
			fmt.Fprintf(stdout, "%s", out)
		}
		if !installed || !loaded {
			return 3
		}
		return 0
	}
	fmt.Fprint(stderr, serviceUsage)
	return 2
}

// llmProxyEnvFlags maps each LLM proxy env var to the daemon flag it
// defaults (registerLLMProxyFlags), in plist order.
var llmProxyEnvFlags = []struct{ env, flag string }{
	{"WORKINGMAN_LLM_PROXY_LISTEN", "--llm-proxy-listen"},
	{"WORKINGMAN_LLM_PROXY_UPSTREAM", "--llm-proxy-upstream"},
	{"WORKINGMAN_LLM_PROXY_CREDENTIAL_REF", "--llm-proxy-credential-ref"},
	{"WORKINGMAN_LLM_PROXY_AUTH_HEADER", "--llm-proxy-auth-header"},
	{"WORKINGMAN_LLM_PROXY_FALLBACK", "--llm-proxy-fallback"},
	{"WORKINGMAN_CAPSULE_ENDPOINT", "--capsule-endpoint"},
	{"WORKINGMAN_CAPSULE_TOKEN_REF", "--capsule-token-ref"},
	{"WORKINGMAN_CAPSULE_GATEWAY_NAME", "--capsule-gateway-name"},
	{"WORKINGMAN_CAPSULE_CONTENT", "--capsule-content"},
	{"WORKINGMAN_CAPSULE_REDACT", "--capsule-redact"},
}

// llmProxyServiceArgs turns the LLM proxy env vars set at install time into
// daemon flags for the plist, because a launchd job does not inherit the
// shell's environment. A flag already in passthrough (the args after "--")
// wins; with WORKINGMAN_LLM_PROXY unset (or not 1) and no --llm-proxy in
// passthrough, nothing is added.
func llmProxyServiceArgs(getenv func(string) string, passthrough []string) []string {
	given := func(flag string) bool {
		for _, a := range passthrough {
			if a == flag || strings.HasPrefix(a, flag+"=") {
				return true
			}
		}
		return false
	}
	on := getenv("WORKINGMAN_LLM_PROXY") == "1"
	if !on && !given("--llm-proxy") {
		return nil
	}
	var args []string
	if on && !given("--llm-proxy") {
		args = append(args, "--llm-proxy")
	}
	for _, m := range llmProxyEnvFlags {
		if v := getenv(m.env); v != "" && !given(m.flag) {
			args = append(args, m.flag, v)
		}
	}
	return args
}

func serviceInstall(args []string, stdout, stderr io.Writer, home, plist, domain string,
	exeFn func() (string, error), lctl launchctlFn) int {
	fs := flag.NewFlagSet("orch service install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var roots rootsFlag
	fs.Var(&roots, "root", "directory to watch (repeatable)")
	logDir := fs.String("log-dir", filepath.Join(home, ".workingman", "logs"), "directory for the daemon and service logs")
	noAC := fs.Bool("no-require-ac", false, "run on battery too (omit --require-ac)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(roots) == 0 {
		fmt.Fprintln(stderr, "orch service install: at least one --root is required")
		return 2
	}
	exe, err := exeFn()
	if err != nil {
		fmt.Fprintf(stderr, "orch service: %v\n", err)
		return 1
	}
	if abs, err := filepath.Abs(*logDir); err == nil {
		*logDir = abs
	}
	cfg := service.Config{
		Binary: exe, Roots: roots, LogDir: *logDir, RequireAC: !*noAC,
		Path:      os.Getenv("PATH"),
		ExtraArgs: append(append([]string{"--audit-log", filepath.Join(*logDir, "audit.log")}, llmProxyServiceArgs(os.Getenv, fs.Args())...), fs.Args()...),
	}
	if err := os.MkdirAll(*logDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "orch service: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		fmt.Fprintf(stderr, "orch service: %v\n", err)
		return 1
	}
	if err := os.WriteFile(plist, cfg.Plist(), 0o644); err != nil {
		fmt.Fprintf(stderr, "orch service: %v\n", err)
		return 1
	}
	_, _ = lctl("bootout", domain+"/"+service.Label) // replace a running copy
	if out, err := lctl("bootstrap", domain, plist); err != nil {
		fmt.Fprintf(stderr, "orch service: launchctl bootstrap: %v\n%s", err, out)
		return 1
	}
	fmt.Fprintf(stdout, "installed %s\nlogs: %s\n", plist, *logDir)
	return 0
}
