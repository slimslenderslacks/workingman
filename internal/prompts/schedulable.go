package prompts

import (
	"bytes"
	"fmt"
)

// SchedulableData is the input of the schedulable sandbox prompt.
type SchedulableData struct {
	// Sandbox is the sandbox's own post-office recipient name, ix-<name>.
	Sandbox string
	// Concierge is the concierge's recipient name.
	Concierge string
}

// Schedulable renders the system prompt a schedulable interactive sandbox's
// agent is started with (`claude --append-system-prompt`,
// docs/explanation/schedulable-sandboxes.md §5.3): it is the post-office
// recipient data.Sandbox, and how it proposes a scheduled project to
// data.Concierge.
func Schedulable(data SchedulableData) (string, error) {
	var buf bytes.Buffer
	if err := tmpls.ExecuteTemplate(&buf, "schedulable.tmpl", data); err != nil {
		return "", fmt.Errorf("prompts: render schedulable.tmpl: %w", err)
	}
	return buf.String(), nil
}
