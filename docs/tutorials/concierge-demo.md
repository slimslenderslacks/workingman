# Tutorial: launch an interactive sandbox with the concierge

A short walkthrough of the sandbox-concierge helper agent: summon it, pick a
harness, model and MCP servers, and get an interactive sandbox in a new
terminal tab. The design behind it is in
[explanation/concierge.md](../explanation/concierge.md).

## Walkthrough

Prerequisites: `orch` running with `--acp-image` (`workingman-service`, i.e. `brew services start workingman`, sets it) and its API on (the default,
`--api=unix`). The concierge is on by default with it. `--concierge=off`
disables it, and `--concierge-dir` (default `~/.workingman/concierge`),
`--concierge-dir-root` (repeatable) and `--concierge-max-per-hour` tune it.
There is at most one concierge. `orch concierge` finds the daemon the way
`orch tui` does: pass `--api <socket|host:port>` when several are running.
It exits with an error when no daemon answers or the concierge is
unavailable.

1. **Summon.** Run `orch concierge` in the terminal you want the sandbox to
   open in. It shows `summoning…` while the daemon starts the
   `sandbox-concierge` session, then attaches to it and shows the
   conversation. The agent introduces itself once its sandbox is up. If a
   concierge is already running (from `:concierge` in the TUI, say), the
   chat joins its conversation instead. Type a line and press Enter to send
   it. Esc or Ctrl-C while the agent is working cancels the turn. PgUp/PgDn
   scroll. New sandbox terminals open as a panel to the right (a tab in
   terminals that cannot split, such as Ghostty) unless you ask the agent
   for a tab, pass `--placement tab`, or press Ctrl-T in the chat to flip
   between the two. The header shows the current choice.
2. **Choices.** The agent reads `choices.json` (harnesses, models, MCP servers,
   candidate working directories) and asks you to pick, for example: harness
   `claude`, model `haiku`, static MCP `github`, dynamic MCPs off, working
   directory `~/dev/myrepo`, sandbox name `demo`.
3. **Launch.** The agent writes `requests/<id>.yaml`; the daemon validates it
   (allowed roots, name, rate limit) and writes `results/<id>.yaml`, first
   `pending`, then `opened`.
4. **Interactive tab.** A new terminal tab (or panel) `ix-demo` appears running the
   sandbox's own interactive claude, in the first working directory. While
   `orch concierge` runs it reports its terminal to the daemon, so the tab
   opens in that terminal. The chat prints a status line like
   `sandbox ix-demo is up: its terminal opened, ix-demo, in ~/dev/myrepo`. It is a plain terminal tab, not an ACP tab, and the chat
   stays open for the next sandbox.
5. **Check.** `sbx ls` shows `ix-demo`; asking for the same name again reports
   `already_open` and focuses the tab.
6. **Quit.** Ctrl-D, or Ctrl-C at an idle prompt, leaves the chat and
   un-summons the concierge (even one it joined), removing its sandbox and
   session. A SIGINT or SIGTERM does the same. If the un-summon fails,
   `orch concierge` says so on stderr. `ix-demo` keeps running: when you are done,
   close its terminal and ask the concierge to delete it (it asks you to
   confirm, since that destroys its conversation history), or run
   `sbx rm ix-demo`.

## A schedulable sandbox

A schedulable sandbox is one whose agent can hand work back to the concierge
to run on a schedule. It needs the MCP gateway (`--mcp-gateway-url`) and
works with any harness (`claude-acp` or `codex-acp`); `choices.json`
`schedulable.available` says whether this daemon can do it. The design is in
[explanation/schedulable-sandboxes.md](../explanation/schedulable-sandboxes.md).

1. **Ask for one.** Tell the concierge "I want something I can schedule in
   `~/dev/myrepo`" (or "run this every morning"). It adds a `schedulable` row
   to the spec table and launches with `schedulable: true`; the daemon adds
   `post-office` to the sandbox's MCP servers. The banner in the new terminal
   says `schedulable: yes`.
2. **First message.** Once the result is `opened`, the concierge sends
   `ix-demo` a post-office notification, `You are a schedulable sandbox`,
   explaining how to propose a schedule. The agent in `ix-demo` reads its mail
   at the start of each turn. It already has its standing instructions: claude
   gets them as `--append-system-prompt`, Codex as `-c
   developer_instructions=…`. (A harness with no such hook gets them in this
   first message instead, and the concierge asks you to tell the agent to
   read its mail once.)
3. **Build and propose.** Work with the agent in `ix-demo` until the job works
   (say, a check for outdated Go dependencies). Ask it to schedule it. It sends
   the concierge a request with `NAME`, `WHAT`, `SCHEDULE`, `STOP`, `MCPS`,
   `REPOS` and `NETWORK` lines. Keep `orch concierge` open: mail only reaches
   it while it is summoned.
4. **Negotiate.** The daemon nudges the concierge ("You have 1 new post-office
   message(s) (from interactive ix-demo) …"). It reads the proposal and, if
   anything is missing (what each run does, the cron, `cron_max_runs` or
   `cron_until`, MCP servers, repos, network), sends `ix-demo` a `QUESTION:`.
   When it knows everything it replies `AGREED:` with what it will create.
5. **Confirm.** The concierge prints the project spec (name, root, cron, stop
   condition, MCPs, repos, network, source sandbox, description) and asks for
   a yes. "No need to confirm" from you, earlier in the chat, skips the
   question; the same words in a message from the sandbox do not.
6. **Created.** It writes a `create_scheduled_project` request. The result is
   `created`, with the new `<root>/<name>/project.md`; the project agent writes
   its `project.yaml` (with `cron` and the stop condition) and the daemon
   schedules it. The concierge tells you and sends `ix-demo` a `CREATED:`
   notification (or `DECLINED:`, if you said no or the daemon rejected it).
   Scheduled runs happen in fresh task sandboxes of that project, not in
   `ix-demo`.

The flow is covered end to end, with fakes, by `TestConciergeEndToEnd` in
`internal/daemon/concierge_e2e_test.go`. The chat itself is tested with a fake
daemon in `internal/conciergetui`.
