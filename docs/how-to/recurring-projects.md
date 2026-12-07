# Make a project recur on a schedule

Add `cron:` and a stop condition to a project, and write its description as a
standing instruction ("triage new issues", "refresh the dependency report").
You get a work stream that re-plans itself on every firing:

```yaml
description: |
  Triage the new issues in docker/gateway and label them.
cron: "0 9 * * 1-5"    # weekdays at 9
cron_max_runs: 30      # or cron_until: 2027-03-01T00:00:00Z
```

```
done ──(cron fires)──> ready + replan: true ──> planning agent ──> working ──> done
```

A schedule without `cron_until:` or `cron_max_runs:` is refused, and the
project is blocked. The rules for both fields are in
[reference/project-yaml.md § Stop conditions](../reference/project-yaml.md#stop-conditions).
In the TUI gallery, a project with a live schedule has a green border
([reference/tui.md § Gallery border colours](../reference/tui.md#gallery-border-colours)).

## What a firing does

A firing on an **idle** project (`done`, or `ready`) starts a new cycle. The
daemon sets `status: ready` and `replan: true`, and the planning agent runs
again. A firing on a project with work in flight (`working`) or one that needs
attention (`blocked`) only re-evaluates it. `cron_max_runs` counts cycles, not
wake-ups, so a firing that starts no cycle isn't charged against it.

The planning agent gets a different prompt when `replan` is set. By default it
follows a "preserve everything already here" rule, which exists for the
incremental case, where a human adds one task through the UI and expects the
rest untouched. With `replan`, it is told to read the previous cycle's tasks
for context and then decide for each task whether to:

- delete it,
- reset it to `ready` to run again, dropping the last run's `summary:`,
  `commits:` and `completed_at:`, or
- leave it `committed`, so it stays settled and still satisfies anything that
  depends on it.

`replan` is owned by the daemon. The daemon sets it on the firing, passes it
to the agent through `.orch/context.yaml`, and clears it once a planning
session has moved the project off `ready`. Agents should not write it.

## Missed firings

Ticks that pass while the laptop sleeps or the daemon is down are not fired
automatically. The sleepy-head agent offers to catch them up, and
`orch catchup <project.yaml>` fires one catch-up cycle. On battery,
`--require-ac` turns firings into missed ticks. See
[run-as-service.md § Missed schedules and sleepy-head](run-as-service.md#missed-schedules-and-sleepy-head).

How the daemon implements the cycle:
[explanation/state-machine.md § idle and the cron-driven recurring cycle](../explanation/state-machine.md#idle-and-the-cron-driven-recurring-cycle).
