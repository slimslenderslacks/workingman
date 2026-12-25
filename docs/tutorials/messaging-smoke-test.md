# Tutorial: end-to-end messaging smoke test

Set-up steps are in the how-to guide [messaging.md](../how-to/messaging.md);
the design is in [explanation/messaging-design.md](../explanation/messaging-design.md).

A manual test of the whole path, on the work setup with the real Slack MCP.
One task asks you two questions and then asks Step-Up for a network route.
You answer the first in the TUI, the second in Slack, and approve the route.
It takes about 15 minutes. Run it after changing any part of messaging, and
record the date and result in [Runs](#runs) at the end of this page.

**The first live run must also confirm the `sbx` syntax** the executor uses
(`policy allow network --sandbox <s> <host>`, `policy rm …`, `policy ls
--sandbox <s>`, design §8.3). It was not checked against a real `sbx` when the
executor was built. If it is wrong, the fix is confined to
`policy.Rule.CLIArgs`, `RemoveCLIArgs` and `ListCLIArgs`.

## Before you start

1. [ ] post-office is set up and running: `orch setup` (or `post-office setup`),
   which also stores the token in the gateway's vault, and `post-office serve` (or the launchd agent) is
   up.
2. [ ] `curl http://localhost:3333/healthz` returns 200. The gateway catalog
   has `post-office` and `slack`.
3. [ ] Slack is configured: `orch slack setup`, then `orch slack test`
   completes the round trip ([channels/slack-mcp.md § Slack smoke
   test](../how-to/channels/slack-mcp.md#slack-smoke-test) covers the channel on its own).
4. [ ] Pick a host that task sandboxes **cannot** reach by default. This
   test uses `httpbin.org`. The task records the status code it gets before
   and after Step-Up (`before:` should be `403`, blocked by the sandbox
   proxy). If your default policy already allows it, use another host
   everywhere below.
5. [ ] Start orch with the gateway and the kit, after post-office:
   `brew services start workingman` (or `scripts/service.sh` in a checkout; both start post-office first), or `orch daemon --root ~/orch --acp-image <image> --mcp-gateway-url
   http://localhost:3333 --workspace-manager=stub`, then attach `orch tui`.
   The audit log shows `step_up_agent_flag` with Step-Up on, and the TUI shows
   the `step-up` session.

## The project

Create `~/orch/messaging-smoke/project.yaml`:

```yaml
description: Manual smoke test of agent messaging (docs/tutorials/messaging-smoke-test.md).
branch: messaging-smoke
status: working
updated_by: agent
```

and `~/orch/messaging-smoke/tasks/ask.yaml`:

```yaml
name: ask
description: |
  This is a manual test of the post-office messaging tools. Do exactly this,
  in order, and write each result to answers.txt in your working directory:

  1. send_request to the operator: subject "Smoke test: question 1",
     body "Answer from the TUI.", options ["red", "blue"]. Loop on
     wait_for_response until it is answered. Write "q1: <option> <response>".
  2. send_request to the operator: subject "Smoke test: question 2",
     body "Answer from Slack, in the thread." Loop on wait_for_response
     until it is answered. Write "q2: <via> <response>".
  3. Run: curl -sS -o /dev/null -w '%{http_code}' https://httpbin.org/get
     and write "before: <code>".
  4. send_request with recipient "step-up": subject "Need network access to
     httpbin.org", body "This smoke-test task must reach https://httpbin.org
     (the curl in step 3 was blocked)." Loop on wait_for_response until it
     is answered. Write "step-up: <response>".
  5. Run the same curl again and write "after: <code>".
  6. send_notification to the operator: subject "Smoke test done", body the
     contents of answers.txt.
  Then set this task to status: success.
depends_on: []
static_mcps: [post-office]
status: ready
attempts: 0
model: default
```

(With a real workspace manager, give the project `repos:` as usual. Stub mode
needs none.)

## Question 1: answered in the TUI

6. [ ] Within a minute the TUI badge shows `✉ 1 ?` and the bell rings.
7. [ ] Slack's DM-to-self gets `❓ [req …] task ask (messaging-smoke)` /
   `Smoke test: question 1` with `Options: 1) red  2) blue`.
   `orch slack status` lists it as an open watched request.
8. [ ] Press `I`. The request is the first row, with `slack` in its right
   column. The body and options show below it.
9. [ ] Press `2`. The row greys out (`sending…`), then disappears within a
   few seconds. The badge goes away.
10. [ ] In Slack, the request's thread gets `✅ [req …] Answered via tui:
    blue`, and the request gets a ✅ reaction (**answered elsewhere**).
11. [ ] Reply `red` in that thread. Within a poll interval you get `This
    request is already closed (answered via tui).`, and the agent does not
    get it.

## Question 2: answered in Slack

12. [ ] The second request appears in the TUI (`✉ 1 ?`) and in Slack.
13. [ ] Leave the TUI on the inbox (`I`) and reply `from slack` **in the
    request's Slack thread**.
14. [ ] Within about 20 s the thread gets `✅ Sent to task ask
    (messaging-smoke)`. In the TUI, the row greys out as `answered via
    slack`, then **disappears**, and the badge goes away.
15. [ ] No `Answered via` note is posted in that Slack thread: the channel
    that answered gets none. Any other channel you have configured (Signal,
    WhatsApp) gets `✅ [req …] Answered via slack: from slack`.

## Step-Up: a network route that needs approval

16. [ ] The TUI inbox shows a **To agents** row: `task ask → step-up`, `Need
    network access to httpbin.org`, turning to `received` once Step-Up takes
    it. Pressing `enter` or `d` on it says it is read-only. Nothing about it
    is posted to Slack.
17. [ ] Step-Up asks you: a request from `step-up` with options `approve` /
    `deny`, in the TUI and in Slack, whose body has the line
    `CHANGE: sandbox_network_allow httpbin.org → <the task's sandbox>`.
18. [ ] Answer `1` (approve) in the TUI, or `#<short id> approve` / a thread
    reply `approve` in Slack. The other place gets the answered-elsewhere
    note.
19. [ ] Within a minute or so:
    - [ ] you get the notification `🔓 Step-Up allowed httpbin.org for task
      ask (messaging-smoke) (approved via tui)` (or `via slack`);
    - [ ] `sbx policy ls --sandbox <the task's sandbox>` on the host lists
      the allow rule for `httpbin.org` (**this confirms the `sbx` syntax**);
    - [ ] `tasks/ask.yaml` has gained `policies: [{action: allow, type:
      network, resource: httpbin.org}]`, and nothing else in it changed;
    - [ ] `~/.workingman/step-up/results/` has the op's result with
      `status: applied`, and `~/.workingman/step-up/audit.jsonl` has a line
      for it with the `sbx` command and output.
20. [ ] The task's `answers.txt` (or the notification `Smoke test done`)
    reads `q1: blue blue`, `q2: slack from slack`, `before: 403`, a
    `step-up:` line saying access was granted, and `after: 200`. The task
    ends `status: success`.

## Optional checks

21. [ ] **Refusal path.** Ask again, answer `deny`. The agent's
    `wait_for_response` returns Step-Up's reply that the operator declined,
    and no op is written.
22. [ ] **Kill switch.** `touch ~/.workingman/step-up/disabled`, then
    approve another allow. The result is `rejected` (`the Step-Up executor is
    disabled`). `rm` the file afterwards.
23. [ ] **Revoke.** Ask Step-Up to revoke `httpbin.org`. No approval is
    needed. The rule leaves `sbx policy ls` and `policies:`, and you get a
    `🔒` notification.
24. [ ] **Cancel.** Have an agent `cancel_request` an open request. The TUI
    row disappears, and Slack gets `⌛ No longer needed — <reason>` with a 🚫
    reaction.
25. [ ] **No channels.** Move `~/.workingman/channels.yaml` aside and restart
    orch. A request appears only in the TUI and is answered there as in steps
    6–9.

## Cleanup

Set the project to `status: done` (or `:cleanup` it), and remove the
`httpbin.org` rule if you did not revoke it: `sbx policy rm network --sandbox
<sandbox> --resource httpbin.org`.

## Runs

| Date | Result | Notes |
|---|---|---|
| — | not yet run live | Written 2026-11-20 in a sandbox with no `sbx` and no access to the host's TUI or Slack. The steps follow the code as built. The first live run must confirm the `sbx` syntax (step 19). |
