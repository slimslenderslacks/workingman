package hostgit

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// pinnedEnv is set on every command, after the inherited GIT_* variables are
// dropped. See the package doc for why each one is here.
var pinnedEnv = []string{
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_TERMINAL_PROMPT=0",
	"GIT_ASKPASS=",
	"GIT_SSH_COMMAND=ssh",
	"GIT_SSH_VARIANT=ssh",
	"GIT_PAGER=cat",
	"GIT_EDITOR=:",
	"GIT_SEQUENCE_EDITOR=:",
	"GIT_PROXY_COMMAND=",
	"GIT_ALLOW_PROTOCOL=ssh:https:file",
}

// pinnedConfig overrides the repo's config for keys that run a program or
// change where git connects.
var pinnedConfig = [][2]string{
	{"core.hooksPath", "/dev/null"},
	{"core.fsmonitor", "false"},
	{"core.sshCommand", "ssh"},
	{"ssh.variant", "ssh"},
	{"core.pager", "cat"},
	{"core.editor", ":"},
	{"sequence.editor", ":"},
	{"core.askPass", ""},
	{"credential.helper", ""},
	{"core.alternateRefsCommand", "true"},
	{"core.attributesFile", "/dev/null"},
	{"protocol.ext.allow", "never"},
	{"gpg.program", "gpg"},
	{"gpg.ssh.program", "ssh-keygen"},
	{"gpg.x509.program", "gpgsm"},
	{"fetch.recurseSubmodules", "false"},
	{"push.recurseSubmodules", "no"},
	{"submodule.recurse", "false"},
}

// subcommandFlags are inserted right after the subcommand, for the settings
// config cannot override.
var subcommandFlags = map[string][]string{
	"push":      {"--no-verify", "--receive-pack=git-receive-pack"},
	"fetch":     {"--upload-pack=git-upload-pack"},
	"pull":      {"--upload-pack=git-upload-pack"},
	"clone":     {"--upload-pack=git-upload-pack"},
	"ls-remote": {"--upload-pack=git-upload-pack"},
	"diff":      {"--no-ext-diff", "--no-textconv"},
	"log":       {"--no-ext-diff", "--no-textconv"},
	"show":      {"--no-ext-diff", "--no-textconv"},
}

// Command builds the hardened `git -C dir args...`. When dir is not empty it
// first lists the repo's effective config there to neutralise its named
// filter, merge and hook drivers, and fails if that listing fails. dir may be
// "" for commands that need no repo (`git version`, `git init <path>`).
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	overrides := append([][2]string(nil), pinnedConfig...)
	if dir != "" {
		drivers, err := namedDriverOverrides(ctx, dir)
		if err != nil {
			return nil, err
		}
		overrides = append(overrides, drivers...)
	}
	return command(ctx, dir, overrides, args), nil
}

func command(ctx context.Context, dir string, overrides [][2]string, args []string) *exec.Cmd {
	full := []string{"--no-pager"}
	if dir != "" {
		full = append(full, "-C", dir)
	}
	if len(args) > 0 {
		full = append(full, args[0])
		full = append(full, subcommandFlags[args[0]]...)
		full = append(full, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = environ(overrides)
	return cmd
}

// environ is the inherited environment without GIT_* and SSH_ASKPASS*, plus
// pinnedEnv and the overrides as GIT_CONFIG_COUNT/KEY_n/VALUE_n.
func environ(overrides [][2]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "SSH_ASKPASS") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, pinnedEnv...)
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(overrides)))
	for i, o := range overrides {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+o[0], "GIT_CONFIG_VALUE_"+n+"="+o[1])
	}
	return env
}

// namedDriverOverrides lists the repo's config at dir (`git config --list
// -z`, includes resolved, run itself with only the pinned overrides — listing
// config runs nothing) and returns an override for every program-running key
// under a driver name the repo chose.
func namedDriverOverrides(ctx context.Context, dir string) ([][2]string, error) {
	cmd := command(ctx, dir, pinnedConfig, []string{"config", "--list", "-z"})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, gitError([]string{"config", "--list"}, err, stderr.String())
	}
	filters := map[string]bool{}
	merges := map[string]bool{}
	hooks := map[string]bool{}
	for _, entry := range strings.Split(string(out), "\x00") {
		key, _, _ := strings.Cut(entry, "\n")
		section, rest, ok := strings.Cut(key, ".")
		if !ok {
			continue
		}
		dot := strings.LastIndex(rest, ".")
		if dot < 0 {
			continue
		}
		sub := rest[:dot]
		switch strings.ToLower(section) {
		case "filter":
			filters[sub] = true
		case "merge":
			merges[sub] = true
		case "hook":
			hooks[sub] = true
		}
	}
	var o [][2]string
	for _, d := range sortedKeys(filters) {
		o = append(o,
			[2]string{"filter." + d + ".clean", ""},
			[2]string{"filter." + d + ".smudge", ""},
			[2]string{"filter." + d + ".process", ""},
			[2]string{"filter." + d + ".required", "false"})
	}
	for _, d := range sortedKeys(merges) {
		o = append(o, [2]string{"merge." + d + ".driver", "false"})
	}
	for _, h := range sortedKeys(hooks) {
		o = append(o, [2]string{"hook." + h + ".command", "true"})
	}
	return o, nil
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Output runs the hardened `git -C dir args...` and returns its stdout. A
// failure's error carries git's stderr and wraps the *exec.ExitError, so
// callers can still test the exit code.
func Output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd, err := Command(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, gitError(args, err, stderr.String())
	}
	return out, nil
}

// Combined runs the hardened `git -C dir args...` and returns its stdout and
// stderr interleaved, which on failure is what explains it.
func Combined(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd, err := Command(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func gitError(args []string, err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
}
