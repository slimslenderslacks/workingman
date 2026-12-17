package main

import (
	"bytes"
	"errors"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
)

func TestParseDaemonFlagsAPIDefault(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		api      string
		explicit bool
	}{
		{"defaults to unix", []string{"--root", "/r"}, "unix", false},
		{"explicit off wins", []string{"--root", "/r", "--api=off"}, "off", true},
		{"explicit loopback wins", []string{"--root", "/r", "--api", "loopback"}, "loopback", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			o, err := parseDaemonFlags(c.args, &out)
			if err != nil {
				t.Fatalf("parse: %v\n%s", err, out.String())
			}
			if o.apiMode != c.api || o.apiExplicit != c.explicit {
				t.Errorf("api=%q explicit=%v, want %q %v", o.apiMode, o.apiExplicit, c.api, c.explicit)
			}
			if len(o.roots) != 1 || o.roots[0] != "/r" {
				t.Errorf("roots = %v", o.roots)
			}
		})
	}
}

func TestParseDaemonFlagsSharedFlags(t *testing.T) {
	o, err := parseDaemonFlags([]string{"--root", "/a", "--root", "/b", "--acp-image", "img:1", "--max-parallel-tasks", "3", "--workingman-agent=off", "--api-listen", "/tmp/x.sock"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.roots) != 2 || o.acpImage != "img:1" || o.maxParallelTasks != 3 || o.workingmanMode != workingmanOff || o.apiListen != "/tmp/x.sock" {
		t.Errorf("%+v", o)
	}
}

func TestParseDaemonFlagsErrors(t *testing.T) {
	var out bytes.Buffer
	if _, err := parseDaemonFlags(nil, &out); err == nil || !strings.Contains(out.String(), "at least one --root is required") || !strings.Contains(out.String(), "usage: orch daemon") {
		t.Errorf("no --root: %v\n%s", err, out.String())
	}
	out.Reset()
	if _, err := parseDaemonFlags([]string{"--root", "/r", "stray"}, &out); err == nil || !strings.Contains(out.String(), `unexpected argument "stray"`) {
		t.Errorf("stray argument: %v\n%s", err, out.String())
	}
	out.Reset()
	if _, err := parseDaemonFlags([]string{"--root", "/r", "--no-such-flag"}, &out); err == nil {
		t.Error("an unknown flag was accepted")
	}
	out.Reset()
	if _, err := parseDaemonFlags([]string{"--root", "/r", "--headless"}, &out); err == nil {
		t.Error("--headless is still a daemon flag")
	}
}

func TestDaemonCommandUsage(t *testing.T) {
	var out bytes.Buffer
	if _, err := parseDaemonFlags([]string{"-h"}, &out); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h: %v", err)
	}
	usage := out.String()
	for _, want := range []string{
		"usage: orch daemon --root <dir>", "orch daemon --root ~/orch &", "nohup orch daemon", "SIGHUP", "daemon.log", "orch tui",
		"-api string", `(default "unix")`, "-acp-image", "-max-parallel-tasks",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("orch daemon -h does not mention %q:\n%s", want, usage)
		}
	}
}

// shortTempDir is a temp dir short enough for a unix socket path (sun_path
// is ~104 bytes on macOS, and t.TempDir() can be longer than that).
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "od")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestAPIInUse(t *testing.T) {
	dir := shortTempDir(t)
	unix := func(path string) api.Config { return api.Config{Mode: api.ModeUnix, Listen: path} }

	if err := apiInUse(unix(filepath.Join(dir, "missing.sock"))); err != nil {
		t.Errorf("missing socket: %v", err)
	}

	live := filepath.Join(dir, "live.sock")
	ln, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := apiInUse(unix(live)); err == nil || !strings.Contains(err.Error(), "already serving the API on "+live) {
		t.Errorf("live socket: %v", err)
	}

	// A socket left behind by a daemon that died: nothing answers, so the
	// API may replace it.
	stale := filepath.Join(dir, "stale.sock")
	sln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	sln.(*net.UnixListener).SetUnlinkOnClose(false)
	sln.Close()
	if _, err := os.Lstat(stale); err != nil {
		t.Fatalf("stale socket not left behind: %v", err)
	}
	if err := apiInUse(unix(stale)); err != nil {
		t.Errorf("stale socket: %v", err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := apiInUse(unix(file)); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("regular file: %v", err)
	}

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	if err := apiInUse(api.Config{Mode: api.ModeLoopback, Listen: tcp.Addr().String()}); err == nil {
		t.Error("a loopback address in use was not reported")
	}
	if err := apiInUse(api.Config{Mode: api.ModeLoopback, Listen: "127.0.0.1:0"}); err != nil {
		t.Errorf("port 0: %v", err)
	}
}

func TestCheckBackgroundAPIWarnsWhenOff(t *testing.T) {
	var w bytes.Buffer
	if err := checkBackgroundAPI(api.Config{Mode: api.ModeOff}, &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.String(), "warning") || !strings.Contains(w.String(), "`orch tui` will not be able to attach") {
		t.Errorf("--api=off warning = %q", w.String())
	}
	w.Reset()
	dir := shortTempDir(t)
	if err := checkBackgroundAPI(api.Config{Mode: api.ModeUnix, Listen: filepath.Join(dir, "api.sock")}, &w); err != nil || w.Len() != 0 {
		t.Errorf("free socket: %v %q", err, w.String())
	}
}

func TestDaemonStartLine(t *testing.T) {
	def, err := workingmanDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	line := daemonStartLine(4242, api.Config{Mode: api.ModeUnix, Listen: api.SocketPath(def)}, "/l/daemon.log")
	for _, want := range []string{"pid 4242", "unix:" + api.SocketPath(def), "attach with `orch tui`", "/l/daemon.log"} {
		if !strings.Contains(line, want) {
			t.Errorf("start line %q does not mention %q", line, want)
		}
	}
	if strings.Contains(line, "\n") {
		t.Errorf("start line is more than one line: %q", line)
	}
	line = daemonStartLine(1, api.Config{Mode: api.ModeUnix, Listen: "/x/other.sock"}, "/l/daemon.log")
	if !strings.Contains(line, "orch tui --api /x/other.sock") {
		t.Errorf("non-default socket start line = %q", line)
	}
	if line := daemonStartLine(1, api.Config{Mode: api.ModeOff}, "/l/daemon.log"); !strings.Contains(line, "API off") {
		t.Errorf("api off start line = %q", line)
	}
}

// `orch daemon` refuses to start while another daemon answers on its socket,
// before it opens the audit log or builds anything. It exits, so it runs in a
// child of this test binary.
func TestDaemonCommandRefusesLiveSocket(t *testing.T) {
	if os.Getenv("ORCH_DAEMON_CHILD") == "1" {
		runDaemonCommand(strings.Fields(os.Getenv("ORCH_DAEMON_ARGS")))
		return
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	audit := filepath.Join(dir, "logs", "audit.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDaemonCommandRefusesLiveSocket$")
	cmd.Env = append(os.Environ(), "ORCH_DAEMON_CHILD=1",
		"ORCH_DAEMON_ARGS=--root "+dir+" --api-listen "+sock+" --sessions-root "+filepath.Join(dir, "sessions")+" --audit-log "+audit)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, want 1\n%s", err, out)
	}
	if !strings.Contains(string(out), "another orch daemon is already serving the API on "+sock) {
		t.Errorf("output does not explain the refusal:\n%s", out)
	}
	if _, err := os.Stat(audit); !os.IsNotExist(err) {
		t.Errorf("audit log was created before the check: %v", err)
	}
}
