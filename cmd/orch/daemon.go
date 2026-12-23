package main

import (
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
)

// daemonUsageHeader is the top of `orch daemon -h`; the shared daemon flags
// follow it.
const daemonUsageHeader = `usage: orch daemon --root <dir> [flags]

Run the daemon, with its API on a unix socket (--api=unix unless --api says
otherwise) so ` + "`orch tui`" + ` can attach. It can be put in the
background and outlives the terminal it was started from:

  orch daemon --root ~/orch &
  nohup orch daemon --root ~/orch --acp-image <image> &

It ignores SIGHUP, never reads stdin, and writes log output to daemon.log
beside the audit log; SIGINT or SIGTERM shut it down cleanly. A second daemon
on the same API socket is refused.

Flags:

`

// runDaemonCommand implements `orch daemon`: the daemon, background-friendly,
// with `orch tui` and `orch gui-login` as clients over its API.
func runDaemonCommand(args []string) {
	serveDaemon(mustParseDaemonFlags(args))
}

// checkBackgroundAPI vets `orch daemon`'s API configuration before anything
// starts: --api=off only warns (on w) that nothing can attach, while an API
// address another process already answers on is an error.
func checkBackgroundAPI(cfg api.Config, w io.Writer) error {
	if !cfg.Enabled() {
		fmt.Fprintln(w, "orch daemon: warning: --api=off: `orch tui` will not be able to attach to this daemon")
		return nil
	}
	return apiInUse(cfg)
}

// apiInUse reports an error when another process (another orch daemon,
// most likely) answers on the API address cfg would listen on. A stale unix
// socket that nothing answers on is not an error: the API replaces it when
// it starts. A loopback address asking for port 0 can never be in use.
func apiInUse(cfg api.Config) error {
	switch cfg.Mode {
	case api.ModeUnix:
		fi, err := os.Lstat(cfg.Listen)
		if err != nil {
			return nil
		}
		if fi.Mode()&fs.ModeSocket == 0 {
			return fmt.Errorf("%s exists and is not a socket", cfg.Listen)
		}
		if c, err := net.DialTimeout("unix", cfg.Listen, time.Second); err == nil {
			c.Close()
			return fmt.Errorf("another orch daemon is already serving the API on %s (attach to it with `orch tui`, or stop it first)", cfg.Listen)
		}
	case api.ModeLoopback:
		if _, port, err := net.SplitHostPort(cfg.Listen); err != nil || port == "0" {
			return nil
		}
		if c, err := net.DialTimeout("tcp", cfg.Listen, time.Second); err == nil {
			c.Close()
			return fmt.Errorf("another process is already listening on %s (is another orch daemon running?)", cfg.Listen)
		}
	}
	return nil
}

// prepareBackground detaches `orch daemon` from its terminal: closing the
// terminal (SIGHUP) does not kill it, a background job's stray terminal I/O
// (SIGTTIN, SIGTTOU) does not stop it, and stdin is /dev/null so nothing can
// ever block reading it. SIGINT and SIGTERM are left to the daemon's own
// shutdown.
func prepareBackground() {
	signal.Ignore(syscall.SIGHUP, syscall.SIGTTIN, syscall.SIGTTOU)
	if null, err := os.Open(os.DevNull); err == nil {
		os.Stdin = null
	}
}

// daemonStartLine is the one line `orch daemon` prints on stderr once it is
// up: its pid, where the API listens and how to attach.
func daemonStartLine(pid int, cfg api.Config, logPath string) string {
	where := "API off, nothing can attach"
	switch cfg.Mode {
	case api.ModeUnix:
		attach := "orch tui"
		if def, err := workingmanDirFor(""); err == nil && api.SocketPath(def) != cfg.Listen {
			attach = "orch tui --api " + cfg.Listen
		}
		where = fmt.Sprintf("API on unix:%s; attach with `%s`", cfg.Listen, attach)
	case api.ModeLoopback:
		where = fmt.Sprintf("API on http://%s; attach with `orch tui`", cfg.Listen)
	}
	return fmt.Sprintf("orch daemon: running as pid %d, %s (log: %s)", pid, where, logPath)
}
