# Next steps: how to test dynamic toolchains

A checklist for trying the dynamic-toolchains feature for real. Concepts are in
[explanation/dynamic-toolchains.md](../explanation/dynamic-toolchains.md), the
file format in [reference/toolchain-file.md](../reference/toolchain-file.md).
Everything below was checked against `workingman` (`cmd/orch/toolchain.go`,
`cmd/orch/daemon_flags.go`, `internal/toolchain`, `internal/runner/toolchain_launch.go`)
and `acp-kit` (`nix/build-image`, `nix/Dockerfile`, `nix/smoke-test`, `Makefile`).

Everything here is behind `--dynamic-toolchains`. A daemon started without it
is unchanged by this feature (static images, no toolchain files read, no
builds, no toolchain text in agent prompts; see
[explanation](../explanation/dynamic-toolchains.md#with-the-flag-off-nothing-changes)),
so trying the feature out does not affect anyone who has not enabled it. To
compare, run one daemon with the flag and one without.

Shell variables used throughout (adjust the paths):

```sh
export ACP_KIT=~/dev/acp-kit           # an acp-kit checkout that has nix/build-image
export WM=~/dev/workingman             # a workingman checkout
export REG=docker.io/slimslenderslacks
```

---

## 1. Do I need to build and push the nix image from acp-kit?

**No. Nothing has to be pre-pushed.** There is no shared "base" image that the
daemon pulls. For every launch the daemon computes a ref

```
docker.io/slimslenderslacks/toolchain-<claude-code|codex>:<12 hex>
```

(tag = sha256 of builder schema version, harness, `nix/IMAGE_VERSION` and the
merged spec digest), asks the registry for it (`podman manifest inspect`), and if
it is missing runs `$ACP_KIT/nix/build-image --container podman --harness … --tag <ref> [--nixpkgs …] [--packages "…"]`
and `podman push <ref>` itself. That build starts `FROM docker.io/docker/sandbox-templates:claude-code-docker`
(or `:codex`), a public image, so nothing of yours is a prerequisite.
**A repo with no `.workingman-toolchain.yaml` also gets a daemon-built image**
(the `base` target: nix + bridge, no packages), under its own tag.

What the daemon does need on the host that runs it:

| Need | Why |
|---|---|
| podman (`nix shell nixpkgs#podman`, or brew) | build, `manifest inspect`, push |
| an acp-kit checkout with `nix/build-image` | the build context (`--toolchain-kit-dir`); its `nix/IMAGE_VERSION` is part of the tag |
| `podman login docker.io` as the user that runs the daemon, account able to push to `slimslenderslacks` | push; without it the launch falls back to the static image |
| `slimslenderslacks/toolchain-claude-code` and `…/toolchain-codex` **public** on Docker Hub | sbx pulls them anonymously |
| egress to `cache.nixos.org`, `channels.nixos.org`/`github.com`, `releases.nixos.org`, npm, NodeSource | the build (see `nix/Dockerfile`) |

### Optional but recommended: pre-build once by hand

The first launch otherwise blocks on a cold build (several minutes; the bound is
`--toolchain-timeout`, 45m) and a first failure shows up as a fallback in the
middle of a task. Doing it once yourself flushes out podman/login/network
problems first. Ordered steps:

```sh
# 1. podman (macOS/Windows need the VM; Linux skips it)
nix shell nixpkgs#podman nixpkgs#gnumake      # or: brew install podman
podman machine init && podman machine start   # once, macOS only
export CONTAINER=podman                        # see the note below the steps

# 2. registry login, as the same user that runs the daemon
podman login docker.io                         # slimslenderslacks (or an account with push rights)

# 3. acp-kit unit checks (no container runtime, no credentials)
cd $ACP_KIT && make test-nix

# 4. build + smoke test a local image (does NOT push)
make nix-image-verify CONTAINER=podman NIX_HARNESS=claude \
     NIX_PACKAGES="jq ripgrep" NIX_BINS="jq rg"
#    expected tail:
#    ok   claude-acp-client -> /usr/local/bin/claude-acp-client
#    ok   claude-acp-shim ... claude-acp-real ... nix ... jq ... rg
#    docker.io/slimslenderslacks/claude-code-acp-nix:0.1.0: smoke test passed (harness=claude, version=0.1.0)
```

> **Container CLI.** acp-kit's `make nix-image-*` targets (and `nix/build-image`,
> `nix/smoke-test`) pick the CLI from `CONTAINER`: docker if it is on PATH, else
> podman, else an error. A fix for older checkouts, whose default was always
> `docker` (`nix/build-image: line 53: docker: command not found` on a podman-only
> host): `export CONTAINER=podman` (done in step 1) or pass `CONTAINER=podman` to
> every `make nix-image-*` command, as shown here. An explicit value always wins.

`make nix-image-push` (= build + verify + `push $(NIX_TAG)`) is **optional**. It
needs `podman login docker.io` first (step 2) and pushes to
`docker.io/slimslenderslacks/claude-code-acp-nix:<IMAGE_VERSION>`:

```sh
make nix-image-push CONTAINER=podman NIX_HARNESS=claude \
     NIX_PACKAGES="jq ripgrep" NIX_BINS="jq rg"
```

**The daemon never uses that repo** (it builds and pushes its own `toolchain-*`
images); it is a manual artifact only (useful to confirm the push and
public-visibility path works, see step 6). The refs the daemon uses are
produced in step 5 below. Repeat step 4 with `NIX_HARNESS=codex` if you will test codex.

```sh
# 5. build and push exactly what the daemon would, for a repo with no toolchain file
cd /path/to/some/repo
orch toolchain show  --acp-kit $ACP_KIT            # prints the ref, "available: no"
orch toolchain build --acp-kit $ACP_KIT            # "built and pushed docker.io/slimslenderslacks/toolchain-claude-code:<tag>"
orch toolchain build --acp-kit $ACP_KIT --harness codex
tail -f ~/.workingman/toolchain/logs/toolchain-claude-code-<tag>.log   # in another terminal

# 6. make the repos public (Docker Hub: Repository -> Settings -> Visibility), then prove sbx can pull
podman manifest inspect docker.io/slimslenderslacks/toolchain-claude-code:<tag> >/dev/null && echo registry-ok
orch harness check claude-acp   # does not exercise the toolchain image; the real proof is a task launch
# after a task launches on the image, it appears here (the pull succeeded):
sbx template ls | grep toolchain-
```

Without a login, `curl -s https://hub.docker.com/v2/repositories/slimslenderslacks/toolchain-claude-code/ | grep is_private`
(expect `"is_private": false`) is a login-free check that the repo is public.

---

## 2. After rebuilding and restarting workingman

```sh
cd $WM && task build                  # bin/orch (and the others)
# brew-service dev loop:  task daemon-restart
```

### Enable the gate and pass the flags

All toolchain flags are `orch daemon` flags, ACP mode only (the built-in
`claude-acp` / `codex-acp` harnesses; harnesses from `harnesses.yaml` are
never rewritten).

```sh
orch daemon <your usual flags> \
  --dynamic-toolchains \
  --toolchain-kit-dir $ACP_KIT \
  --toolchain-podman "$(command -v podman)" \
  --toolchain-store ~/.workingman/toolchain \
  --toolchain-timeout 45m
```

Equivalent environment: `WORKINGMAN_DYNAMIC_TOOLCHAINS=1`, `WORKINGMAN_ACP_KIT=$ACP_KIT`,
`WORKINGMAN_PODMAN=/path/to/podman`. The daemon exits at startup
(`orch: --dynamic-toolchains: --toolchain-kit-dir (or $WORKINGMAN_ACP_KIT) is required`) if the kit dir is missing.

Under `brew services` there is no way to add flags and launchd sets no
environment. Run the service script by hand with flags, which `service.sh`
passes on to `orch daemon` (usage line: `service.sh [<orch daemon flags>...]`):

```sh
brew services stop workingman
$WM/scripts/service.sh --dynamic-toolchains --toolchain-kit-dir $ACP_KIT --toolchain-podman "$(command -v podman)"
```

Confirm it took: `orch status` / the first lines of `~/orch/daemon.log`. The
only direct positive signal is later (a task whose image is a `toolchain-…` ref);
a launch with the gate on and a broken setup logs `runner: toolchain: …`.

### Dry-run resolution before launching real tasks

`orch toolchain key|show|build` does what the daemon does at launch, for the
repo dirs you give (default `.`), merged. The CLI flag is `--acp-kit` (the
daemon's `--acp-kit` is a different flag: the sbx kit).

```sh
export WORKINGMAN_ACP_KIT=$ACP_KIT WORKINGMAN_PODMAN="$(command -v podman)"   # or pass --acp-kit/--podman each time
cd /path/to/repo-without-toolchain-file
orch toolchain key                    # docker.io/slimslenderslacks/toolchain-claude-code:<tagA>
orch toolchain show
#   nixpkgs: (none)
#   packages: (none)
#   ref: docker.io/slimslenderslacks/toolchain-claude-code:<tagA>
#   available: yes            <- after step 5 above; "no (run `orch toolchain build`)" before

orch toolchain add ripgrep jq         # writes .workingman-toolchain.yaml (sorted, deduped)
orch toolchain key                    # a NEW tag <tagB>
orch toolchain show                   # packages: jq ripgrep ; available: no (run `orch toolchain build`)
orch toolchain build                  # built and pushed ...:<tagB>   (rerun: "already available: ...")
orch toolchain key --harness codex    # different repo name, different tag
```

---

## 3. End-to-end test plan

Use a scratch repo with **no** `.workingman-toolchain.yaml`, in a throwaway
project (register it like any project, `harness:` unset so it is `claude-acp`).
Keep `~/orch/daemon.log` and the task file visible:

```sh
tail -f ~/orch/daemon.log | grep -i toolchain          # fallbacks and errors
ls ~/.workingman/toolchain/ ~/.workingman/toolchain/logs/
cat ~/.workingman/toolchain/images.json                # recorded refs, built/pushed
sbx ls; sbx template ls                                # sandboxes and pulled images
```

Where to read "what image did the task get": the task file's `resolved_harness:`
(also the TUI, `events` wire field `resolved_harness`) records the image the sandbox was created from.

| # | Step | Expect |
|---|---|---|
| 0 | `orch toolchain key` in each test repo; note the tags | the baseline `<tag0>` (no file) |
| 1 | **Task 1**: *"Count the TODO lines in this repo using `rg`; write the count to `todos.txt`."* (a tool the base lacks; use something not preinstalled, e.g. `ripgrep`, `cowsay`, `hello`). Launch it. | Daemon resolves `…/toolchain-claude-code:<tag0>` (cold build → push, a few minutes; log `~/.workingman/toolchain/logs/toolchain-claude-code-<tag0>.log`). `resolved_harness:` = that ref. No `falling back` line. |
| 2 | Watch the agent | runs `nix profile install nixpkgs#ripgrep`, then `orch toolchain add --repo <dir> ripgrep` (or edits the YAML by hand) and **commits** `.workingman-toolchain.yaml` with its work (the prompt in `prompts/task.tmpl` tells it to). If it forgets, the daemon records the installed package itself when the task succeeds (`runner: toolchain: capture:` in the daemon log; an uncommitted change to the file in the task worktree, which the commit agent lands). |
| 3 | After Task 1 merges/lands: `orch toolchain key` in the repo | **new tag `<tag1>` ≠ `<tag0>`** |
| 4 | **Task 2** on the same repo (anything, ideally one that uses `rg`) | Cold build of `<tag1>`; `resolved_harness:` = `…:<tag1>`; inside the sandbox `sbx exec <sandbox> -- sh -c 'command -v rg'` succeeds **without** an install. The agent does not reinstall. |
| 5 | **Cache hit**: launch Task 3 on the same repo | no build: no new log file, `images.json` unchanged, launch fast, same `<tag1>`. (`podman manifest inspect` is skipped when `images.json` says pushed.) |
| 6 | **Tag stability**: reorder/duplicate/comment the `packages:` list (`orch toolchain key` before and after); add `nixpkgs:` blank | tag **unchanged** |
| 7 | **Tag changes**: add another package (`orch toolchain add jq`) | new tag. Change the `nixpkgs:` pin (e.g. `nixos-24.11`) | another new tag. Bump `$ACP_KIT/nix/IMAGE_VERSION` (e.g. `0.1.1`) | every tag changes (revert after) |
| 8 | **Harness change**: `orch toolchain key --harness codex`; then launch a task with `harness: codex-acp` | different repo `toolchain-codex:<tag>`, different tag from claude for the same spec; its own build |
| 9 | **Multi-repo union**: a project with repos A (`ripgrep`) and B (`jq`) | `orch toolchain key repoA-dir repoB-dir` = tag of `packages: jq ripgrep`; a task over both resolves one image with both; `show` lists the union. Give A and B different `nixpkgs:` pins → launch **falls back** with a pin-conflict message (see §4) |
| 10 | **Concurrent launches** of two tasks needing the same new tag | one build (one log, one `built and pushed`), both wait for it |

**Side by side in one plan.** With the daemon on `--dynamic-toolchains`, add
`toolchain: static` to a task file (or ask the planner for it) to keep that task
on the harness's static image, and `toolchain: dynamic` or nothing for a
resolved one. Run the same task both ways and compare `resolved_harness:`. See
[per-task choice](../explanation/dynamic-toolchains.md#per-task-choice-toolchain).

The repo dirs the daemon reads are the repo directories inside the **task
worktree** (`<task worktree>/<repo shortname>`), so the file must be
**committed on the task branch** and in the worktree the task is launched from;
an uncommitted file in your main checkout is not seen. Branch before checking
the tag the daemon will compute: `orch toolchain key <worktree>/<repo>`.

---

## 4. Failure and fallback checks

Fallback is always `runner: toolchain: harness <h>: <err>; falling back to image "<static>"` in
`daemon.log`, and the task then launches from the static image
(`slimslenderslacks/claude-code-acp:<ver>` / the codex image; `resolved_harness:` shows it).
A failed build is not recorded as pushed, so the next launch retries.

Make each break, launch a task with a **new, not-yet-built** package set (cached
tags are served from `images.json` and would hide the failure), confirm, then undo:

| Break | How | Expect in daemon.log |
|---|---|---|
| podman missing | start the daemon with `--toolchain-podman /nonexistent/podman` | `toolchain: podman-missing … podman "/nonexistent/podman" not found`; static image |
| registry login | `podman logout docker.io` (a *not found* is a miss, but auth errors are errors, not a rebuild) | `toolchain: registry …` (manifest inspect) or `toolchain: push …` after the build; static image; build log shows `denied`/`unauthorized` |
| build fails | add a bogus attr: `orch toolchain add notapackage123` and commit | `toolchain: build …` with log path; static image; fix the file, relaunch → builds |
| kit missing | `--toolchain-kit-dir /tmp/nope` is rejected only when empty; with a wrong dir expect `toolchain: kit-missing` | static image |
| pin conflict | two repos with different `nixpkgs:` | `… pin …` error; static image |
| timeout | `--toolchain-timeout 5s` and a cold package set | `toolchain: timeout`; static image |
| **gate off** | restart without `--dynamic-toolchains` (and `WORKINGMAN_DYNAMIC_TOOLCHAINS` unset) | **no** `runner: toolchain:` lines; `resolved_harness:` = static image; the task prompt has no nix paragraph; nothing under `~/.workingman/toolchain` changes. Behaviour identical to before the feature. |
| harness-file harness | task with `harness: claude-acp-java` (registry entry) while gate on | image unchanged (feature skips non-built-in harnesses) |

---

## 5. Known gaps, risks, inconsistencies

- **Cold build blocks the launch.** The task waits (up to `--toolchain-timeout`) for build+push of a new tag; nothing shows progress except `tail -f` of the log. Prebuild with `orch toolchain build`.
- **Docker Hub visibility.** New repos created by the first push may be private depending on the account default; sbx then fails to pull (`sbx create` error, not a fallback — the fallback only covers resolution, not the pull). Check step 6 after the first push of each harness.
- **Architecture.** `podman build` on a macOS machine builds for the VM's arch only (no multi-arch manifest). If the sbx runtime arch differs, the pull/run fails.
- **`orch` inside the sandbox.** The prompt says to run `orch toolchain add` "if `orch` is on your PATH"; it probably is not in the image, so the agent will usually edit the YAML by hand. Both are supported; verify the file is sorted/valid (`orch toolchain show` on the host rejects a bad one).
- **The file must be committed on the task branch** to influence the next launch (it is read from the task worktree). If the agent forgets to commit, the next tag does not change; check task 1's diff.
- **Installs are per sandbox.** If the agent installs but does not record, the package is gone next launch; the loop depends on the agent following the prompt.
- **Unused Make target.** `make nix-image-push CONTAINER=podman` (needs `podman login docker.io`) pushes `…/claude-code-acp-nix:<IMAGE_VERSION>`, which the daemon never reads. It is not a prerequisite.
- **Doc inconsistency (acp-kit):** the header of `nix/build-image` lists `[--print-only]` but the script has no such option (`unknown argument`). The `--help` output prints the same header.
- **Doc inconsistency (workingman):** `orch toolchain` takes `--acp-kit`, the daemon takes `--toolchain-kit-dir`; the daemon's own `--acp-kit` is the unrelated sbx kit. `$WORKINGMAN_ACP_KIT` is the default of both of the toolchain ones and is easy to confuse with the sbx kit.
- **`brew services` cannot pass flags or env**; use `scripts/service.sh <flags>` for testing (§2). No persisted setting for the gate exists in `daemon.yaml`.
- **Registry errors are not retried as rebuilds**: a network or auth error on `manifest inspect` falls back instead of building.
- `nix profile install` at runtime needs egress to cache.nixos.org and nixpkgs sources from inside the sandbox; a restrictive policy makes the agent's install fail even when the image is fine.

### Troubleshooting

| Symptom | Look at / try |
|---|---|
| Task used the static image | `grep 'runner: toolchain' ~/orch/daemon.log` for the reason; gate really on? (`ps aux | grep 'orch daemon'`) |
| `required` at daemon start | pass `--toolchain-kit-dir` or `$WORKINGMAN_ACP_KIT` |
| `nix/build-image: line N: docker: command not found` (or `make: docker: No such file`) | only podman is installed and the acp-kit checkout defaults to `docker`: `export CONTAINER=podman`, or `make nix-image-… CONTAINER=podman`. Current acp-kit auto-detects docker, then podman |
| `podman not found` under launchd | pass `--toolchain-podman <abs path>` |
| Build fails | `~/.workingman/toolchain/logs/<repo>-<tag>.log` (each step `build`/`push` with output); rerun by hand: `orch toolchain build -h`, or `bash $ACP_KIT/nix/build-image --harness claude --tag x --container podman --packages "…"` |
| Wrong/unchanged tag | `orch toolchain show <worktree>/<repo>`; merged spec and ref printed; recall tag also depends on `nix/IMAGE_VERSION` |
| Forces a rebuild | delete the line in `~/.workingman/toolchain/images.json` (and the registry tag) |
| sbx cannot pull | repo private, or push never completed: `podman manifest inspect <ref>` |
| `nix: command not found` in sandbox | the sandbox is not on a toolchain image; check `resolved_harness:` |
