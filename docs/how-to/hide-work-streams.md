# Hide a work stream from the TUI gallery

The gallery is only so many cards wide. A project that is parked, but not
finished enough to clean up and archive, crowds out the ones you're actually
watching. `hide: true` takes a work stream out of the gallery and does nothing
else:

```yaml
hide: true   # defaults to false
```

It is **display only**. The daemon still dispatches a hidden work stream: its
agents still run, its `cron:` still fires, and it still shows up in the state
snapshot (flagged `hidden`). Nothing about the project's lifecycle changes.

| Command / key | Effect |
|---------------|--------|
| `:hide` | sets `hide: true` on the selected work stream; its card disappears on the gallery's next refresh |
| `:show` | clears `hide:`; the work stream is back in the gallery for good |
| `tp` | toggles hidden work streams on and off **in this TUI session** |

`tp` is how you get to a hidden work stream again. With the toggle on, hidden
cards come back into the gallery marked with a `⊘`, so you can select one and
run `:show` on it. The toggle isn't saved: it means "let me see everything for
a moment", not a preference. The footer hint shows which way it is currently
set. A gallery that is empty only because everything in it is hidden says so
(`(none visible — 3 hidden; tp to show)`), so it doesn't look as if the work
streams vanished.

Unlike `:cleanup` and `:review`, `:hide`/`:show` write `project.yaml` as
`updated_by: daemon`. The request flags are written as the agent *so that* the
daemon's fsnotify handler acts on them. Hiding needs the opposite: written as
the agent, it would be routed like any other project change, and on a
`blocked` work stream that would summon the wolf again just for hiding a card.

Like every command in the `:` menu, `:show` has no letter shortcut. Highlight
it with `j`/`k` (or the arrow keys) and press `enter`.
