# Tutorial: launch an interactive sandbox with the concierge

A short walkthrough of the sandbox-concierge helper agent: summon it, pick a
harness, model and MCP servers, and get an interactive sandbox in a new
terminal tab. The design behind it is in
[explanation/concierge.md](../explanation/concierge.md).

## Walkthrough

Prerequisites: `orch` running with `--acp-image` (`workingman-service`, i.e. `brew services start workingman`, sets it). The concierge is on by default
with it. `--concierge=off` disables it, and `--concierge-dir` (default
`~/.workingman/concierge`), `--concierge-dir-root` (repeatable) and
`--concierge-max-per-hour` tune it. There is at most one concierge, and
`orch concierge` fails if the daemon is not running.

1. **Summon.** Run `orch concierge` (or type `:concierge` in the TUI). The CLI
   drops a `summon` marker in the concierge directory
   (`~/.workingman/concierge`); the daemon consumes it and opens the
   `sandbox-concierge` ACP tab. Summoning again just focuses that tab.
2. **Choices.** The agent reads `choices.json` (harnesses, models, MCP servers,
   candidate working directories) and asks you to pick, for example: harness
   `claude`, model `haiku`, static MCP `github`, dynamic MCPs off, working
   directory `~/dev/myrepo`, sandbox name `demo`.
3. **Launch.** The agent writes `requests/<id>.yaml`; the daemon validates it
   (allowed roots, name, rate limit) and writes `results/<id>.yaml`, first
   `pending`, then `opened`.
4. **Interactive tab.** A new terminal tab `ix-demo` appears running the
   sandbox's own interactive claude, in the first working directory. It is a
   plain terminal tab, not an ACP tab; the concierge tab stays open for the
   next sandbox.
5. **Check.** `sbx ls` shows `ix-demo`; asking for the same name again reports
   `already_open` and focuses the tab.

The flow is covered end to end, with fakes, by `TestConciergeEndToEnd` in
`internal/daemon/concierge_e2e_test.go`.
