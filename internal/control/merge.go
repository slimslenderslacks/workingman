package control

import (
	"errors"

	"github.com/slimslenderslacks/work/internal/project"
)

// Merge asks the daemon to run the upstream-merge check for the work stream
// identified by projectPath (the path of its project.yaml) now, instead of
// waiting for the next tick of the periodic merge poll. It sets the one-shot
// MergeNow request flag, written as `agent` so the daemon acts on it.
//
// No status is refused here: the daemon applies the same guards as the
// periodic poll (project working, not opted out, no merge agent already in
// hand) and records the reason in the project's last merge-poll result when it
// turns a request away, so the user sees why rather than a refusal at the
// keyboard.
//
// opts may add a [Check], and [ReportNoop]: a request whose merge_now is
// already set (the daemon has not run it yet) is then left as is.
func Merge(projectPath string, opts ...Option) (string, error) {
	if projectPath == "" {
		return "", errors.New("no work stream selected")
	}
	o := collect(opts)
	err := o.update(projectPath, project.WriterAgent, func(p *project.Project) bool {
		if p.MergeNow && o.noopNow() {
			return false
		}
		p.MergeNow = true
		return true
	})
	if err != nil {
		return "", err
	}
	return DisplayName(projectPath), nil
}
