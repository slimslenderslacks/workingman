package acpwrapper

import (
	"fmt"
	"log"
	"os"

	"github.com/slimslenderslacks/work/internal/lifecycle"
)

// lifecycleTrace is the trace Run times the sandbox's bring-up on: the
// daemon's (LifecycleID) resumed, else a new one. Its lines go to
// LifecycleLog, appended one write per line beside the daemon's own, or to
// stderr when that is unset or cannot be opened. done releases the file.
func (c Config) lifecycleTrace() (tr *lifecycle.Trace, done func()) {
	done = func() {}
	logf := c.lifecycleLogf
	if logf == nil {
		w := os.Stderr
		if c.LifecycleLog != "" {
			f, err := os.OpenFile(c.LifecycleLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: lifecycle log: %v\n", c.SessionID, err)
			} else {
				w, done = f, func() { _ = f.Close() }
			}
		}
		logf = log.New(w, "acp-wrapper ", log.LstdFlags|log.Lmicroseconds).Printf
	}
	o := lifecycle.Options{
		ID:      c.LifecycleID,
		Kind:    c.Kind,
		Sandbox: c.SandboxName,
		Start:   c.LifecycleStart,
		Now:     c.lifecycleNow,
		Logf:    logf,
	}
	if c.LifecycleID != "" {
		return lifecycle.Resume(o), done
	}
	return lifecycle.New(o), done
}
