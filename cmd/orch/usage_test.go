package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// `orch --help` must list every subcommand, and `orch daemon -h` the flags
// that switch the channels feature on.
func TestUsageListsSubcommandsAndFlags(t *testing.T) {
	for _, want := range []string{
		"orch daemon --root <dir>", "orch tui", "orch status", "orch whatsapp <subcommand>", "orch signal <subcommand>", "signal subcommands:", "orch slack <subcommand>", "slack subcommands:",
		"setup ", "test ", "pair ",
		"orch setup", "orch api token", "orch gui-login", "orch session prompt", "orch service", "orch prompts <subcommand>",
	} {
		if !strings.Contains(usageHeader, want) {
			t.Errorf("orch -h does not mention %q:\n%s", want, usageHeader)
		}
	}
	if strings.Contains(usageHeader, "--headless") {
		t.Errorf("orch -h still mentions --headless:\n%s", usageHeader)
	}

	var out bytes.Buffer
	parseDaemonFlags([]string{"-h"}, &out)
	for _, want := range []string{
		"-api", "-api-listen", "-channels-config", "-workingman-agent", "-wolf-host", "-wolf-unblock-grace", "-wolf-idle-timeout", "-state-file", "-acp-kit",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("orch daemon -h does not mention %q:\n%s", want, out.String())
		}
	}
}

// A bare `orch` prints the usage and exits 0.
func TestBareCommandNoArgsPrintsUsage(t *testing.T) {
	var out, errb bytes.Buffer
	args, code := bareCommand(nil, &out, &errb)
	if args != nil || code != 0 {
		t.Errorf("bareCommand() = %v, %d; want nil, 0", args, code)
	}
	if out.String() != usageHeader || errb.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errb.String())
	}
}

// `orch --headless ...`, as launchd plists from the retired `orch service
// install` run it, warns and runs as `orch daemon` without the flag.
func TestBareCommandHeadlessRunsAsDaemon(t *testing.T) {
	cases := []struct {
		args, want []string
	}{
		{[]string{"--headless", "--require-ac", "--root", "/r", "--acp-kit", "k"}, []string{"--require-ac", "--root", "/r", "--acp-kit", "k"}},
		{[]string{"--root", "/r", "-headless"}, []string{"--root", "/r"}},
		{[]string{"--headless=true", "--root", "/r"}, []string{"--root", "/r"}},
		{[]string{"--headless"}, []string{}},
		// After "--" nothing is a flag: the daemon gets it as it is.
		{[]string{"--headless", "--root", "/r", "--", "--headless"}, []string{"--root", "/r", "--", "--headless"}},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		got, code := bareCommand(c.args, &out, &errb)
		if code != 0 || !reflect.DeepEqual(got, c.want) {
			t.Errorf("bareCommand(%q) = %q, %d; want %q, 0", c.args, got, code, c.want)
		}
		if w := errb.String(); strings.Count(w, "\n") != 1 || !strings.Contains(w, "deprecated") || !strings.Contains(w, "orch daemon") {
			t.Errorf("bareCommand(%q) warning = %q, want one deprecation line", c.args, w)
		}
		if out.Len() != 0 {
			t.Errorf("bareCommand(%q) wrote to stdout: %q", c.args, out.String())
		}
	}
}

// Any other bare invocation, the removed daemon+TUI mode, exits 2 and says
// what to run instead.
func TestBareCommandOtherFlagsFail(t *testing.T) {
	for _, args := range [][]string{
		{"--root", "x"},
		{"--root", "x", "--acp-image", "img:1"},
		{"--headless=false", "--root", "x"},
		{"--root", "x", "--", "--headless"},
	} {
		var out, errb bytes.Buffer
		got, code := bareCommand(args, &out, &errb)
		if got != nil || code != 2 {
			t.Errorf("bareCommand(%q) = %q, %d; want nil, 2", args, got, code)
		}
		for _, want := range []string{"integrated daemon+TUI mode was removed", "orch daemon --root", "orch tui", "orch gui-login"} {
			if !strings.Contains(errb.String(), want) {
				t.Errorf("bareCommand(%q) message %q does not mention %q", args, errb.String(), want)
			}
		}
	}
}

// A leading word that is no subcommand — `orch gui`, removed in favour of
// `orch gui-login`, or a typo — is an unknown command, not the removed
// daemon+TUI mode.
func TestBareCommandUnknownCommand(t *testing.T) {
	for _, args := range [][]string{{"gui"}, {"gui", "--project", "p"}, {"frobnicate"}} {
		var out, errb bytes.Buffer
		got, code := bareCommand(args, &out, &errb)
		if got != nil || code != 2 {
			t.Errorf("bareCommand(%q) = %q, %d; want nil, 2", args, got, code)
		}
		if want := "unknown command \"" + args[0] + "\""; !strings.Contains(errb.String(), want) || !strings.Contains(errb.String(), "orch help") {
			t.Errorf("bareCommand(%q) message %q, want %q and `orch help`", args, errb.String(), want)
		}
		if strings.Contains(errb.String(), "daemon+TUI") {
			t.Errorf("bareCommand(%q) message %q talks about the daemon+TUI mode", args, errb.String())
		}
	}
}
