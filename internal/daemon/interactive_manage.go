package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// Errors RestartInteractiveSession and DeleteInteractiveSession return, so the
// API can pick a status.
var (
	// ErrInteractiveNotFound: no tracked interactive session has that name.
	ErrInteractiveNotFound = errors.New("no such interactive session")
	// ErrInteractiveRunning: the session's tab is open, so it cannot be
	// deleted (close the tab first).
	ErrInteractiveRunning = errors.New("interactive session is running")
	// ErrInteractiveSandboxGone: the session's sandbox no longer exists, so
	// there is nothing to resume; delete the session to drop it.
	ErrInteractiveSandboxGone = errors.New("interactive session's sandbox no longer exists")
)

func (d *Daemon) interactiveRecord(name string) (InteractiveSession, error) {
	reg := d.interactiveReg()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	rec, ok := reg.recs[name]
	if !ok {
		return InteractiveSession{}, fmt.Errorf("%w: %q", ErrInteractiveNotFound, name)
	}
	rec.Mounts = slices.Clone(rec.Mounts)
	rec.MCPs = slices.Clone(rec.MCPs)
	return rec, nil
}

// interactiveConvo is the key the claude conversation id of a tracked session
// is derived from, the same one its original launch used (launchSession,
// OpenConciergeSandbox), so a restart resumes the same conversation.
func interactiveConvo(rec InteractiveSession) string {
	switch rec.Kind {
	case InteractiveKindConcierge:
		return "concierge/" + strings.TrimPrefix(rec.Name, conciergeSandboxPrefix)
	case InteractiveKindTask:
		return rec.WorkStream + "/" + rec.Task
	}
	return rec.WorkStream
}

// restartSpec rebuilds the launch spec of a tracked session from its record:
// the same sandbox, mounts, harness, model, MCP set and placement, with NoRecreate set so
// that a sandbox whose mounts changed is an error rather than a new sandbox.
func restartSpec(rec InteractiveSession) runner.InteractiveSpec {
	title := rec.Name
	if rec.Kind != InteractiveKindConcierge {
		title = rec.WorkStream
		if rec.Task != "" {
			title += " " + rec.Task
		}
	}
	gitName, gitEmail := gitsign.Identity()
	spec := runner.InteractiveSpec{
		SandboxName:     rec.Sandbox,
		Workspaces:      slices.Clone(rec.Mounts),
		Cwd:             rec.Cwd,
		ClaudeSessionID: sessionUUID(interactiveConvo(rec)),
		Name:            rec.Name,
		Title:           title,
		Placement:       rec.Placement,
		GitName:         gitName,
		GitEmail:        gitEmail,
		Model:           rec.Model,
		StaticMCPs:      slices.Clone(rec.MCPs),
		NoRecreate:      true,
	}
	if rec.Harness != "default" {
		spec.Harness = rec.Harness
	}
	if rec.DynamicMCPs != nil {
		v := *rec.DynamicMCPs
		spec.DynamicMCPs = &v
	}
	if rec.Kind == InteractiveKindConcierge {
		spec.ExitNotice = conciergeExitNotice(rec.Sandbox)
		// StaticMCPs already holds post-office; the role instructions are
		// rebuilt (a fixed, golden-tested template: its render does not
		// fail), whatever the harness.
		if rec.Schedulable {
			spec.Schedulable = true
			spec.RoleInstructions, _ = schedulableRoleInstructions(rec.Sandbox)
		}
	}
	for _, s := range rec.SigningRepos {
		if r, err := gitsign.ParseRepo(s); err == nil {
			spec.SigningRepos = append(spec.SigningRepos, r)
		}
	}
	return spec
}

// RestartInteractiveSession reopens a tracked interactive session in a new
// terminal tab, attached to its existing sandbox: the same launch path as the
// original (LaunchInteractive), resuming the same claude conversation. It
// never creates a sandbox: when `sbx ls` shows the sandbox gone it fails with
// ErrInteractiveSandboxGone. If the session's tab is still open it is focused
// and a *terminal.AlreadyOpenError is returned with the name. Backs the TUI's
// `r` on an exited agent and POST /interactive-sessions/{name}/restart.
func (d *Daemon) RestartInteractiveSession(ctx context.Context, name string) (string, error) {
	if d.runner == nil {
		return "", fmt.Errorf("interactive sessions need a runner (none configured)")
	}
	rec, err := d.interactiveRecord(name)
	if err != nil {
		return "", err
	}
	// A failed `sbx ls` proves nothing, so the launch goes ahead then.
	d.sandboxLister().Invalidate()
	if live, err := d.liveSandboxes(ctx); err == nil {
		if _, ok := live[rec.Sandbox]; !ok {
			return "", fmt.Errorf("%w: %q (delete the agent to drop it)", ErrInteractiveSandboxGone, rec.Sandbox)
		}
	}
	spec := restartSpec(rec)
	spec.Signing = d.sessionSigning(spec.SigningRepos)
	target, err := d.runner.LaunchInteractive(ctx, spec)
	var already *terminal.AlreadyOpenError
	if errors.As(err, &already) {
		d.trackInteractive(spec, rec.Kind, rec.WorkStream, rec.Task, true)
		d.audit.Log("interactive_already_open", "kind", rec.Kind, "sandbox", rec.Sandbox, "target", target)
		return target, err
	}
	if err != nil {
		d.audit.Log("interactive_restart_failed", "kind", rec.Kind, "sandbox", rec.Sandbox, "error", err.Error())
		return "", err
	}
	d.trackInteractive(spec, rec.Kind, rec.WorkStream, rec.Task, false)
	d.audit.Log("interactive_restart", "kind", rec.Kind, "sandbox", rec.Sandbox, "target", target)
	return target, nil
}

// DeleteInteractiveSession removes a tracked interactive session's sandbox
// (`sbx rm --force`) and forgets the session, so it leaves the agents list. A
// session whose tab is open is refused with ErrInteractiveRunning, and a
// failed `sbx rm` keeps the record so the delete can be retried. A sandbox
// that is already gone is not an error: only the record is dropped. Backs the
// TUI's `d` (after a confirmation) and DELETE /interactive-sessions/{name}.
func (d *Daemon) DeleteInteractiveSession(ctx context.Context, name string) error {
	if d.runner == nil {
		return fmt.Errorf("interactive sessions need a runner (none configured)")
	}
	rec, err := d.interactiveRecord(name)
	if err != nil {
		return err
	}
	if open, known := d.runner.InteractiveTabOpen(name); known && open {
		return fmt.Errorf("%w: close its tab before deleting %q", ErrInteractiveRunning, name)
	}
	d.sandboxLister().Invalidate()
	gone := false
	if live, err := d.liveSandboxes(ctx); err == nil {
		_, ok := live[rec.Sandbox]
		gone = !ok
	}
	if !gone {
		if err := d.runner.RemoveSandbox(ctx, rec.Sandbox); err != nil {
			d.audit.Log("interactive_delete_failed", "kind", rec.Kind, "sandbox", rec.Sandbox, "error", err.Error())
			return fmt.Errorf("remove sandbox %q: %w", rec.Sandbox, err)
		}
		d.sandboxLister().Invalidate()
	}
	reg := d.interactiveReg()
	reg.mu.Lock()
	delete(reg.recs, name)
	reg.saveLocked()
	reg.mu.Unlock()
	d.audit.Log("interactive_delete", "kind", rec.Kind, "sandbox", rec.Sandbox, "name", name)
	return nil
}
