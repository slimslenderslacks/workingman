# Dynamic toolchains

By default every ACP sandbox is created from one of two static images
(`--acp-image` for claude-code, `--codex-image` for codex), so the repos being
worked on cannot change which tools the agent has. With dynamic toolchains the
repos say what they need and the daemon provides an image that has it.

The feature is **off by default** and applies to the built-in harnesses
(`claude-acp`, `codex-acp`) in ACP mode. A harness registered in
`harnesses.yaml` keeps its own image (see
[toolchain-image.md](../how-to/toolchain-image.md)).

## With the flag off nothing changes

Without `--dynamic-toolchains` (and without `WORKINGMAN_DYNAMIC_TOOLCHAINS=1`)
the daemon behaves as it did before this feature existed:

- every task and every other agent uses the static harness image
  (`--acp-image`, `--codex-image`, or the `harnesses.yaml` image);
- no `.workingman-toolchain.yaml` is read, merged or written by the daemon;
- no image is built or pushed, and podman, nix, acp-kit's `nix/build-image` and
  the registry are never touched (the builder is not even constructed, so
  `--toolchain-kit-dir` is not needed);
- no agent prompt mentions toolchains except the planning agent's description
  of the `toolchain:` field, which says it has no effect without the flag; the
  task and commit prompts are the ones from before the feature, and the sandbox
  gets no extra network routes;
- a task's `toolchain:` value is ignored (it still has to be `static` or
  `dynamic`, see below).

The only trace is one log line per launch of a task that asks for `toolchain:
dynamic`, saying the static image is used. The flags `--toolchain-*` are
ignored when the feature is off. `orch toolchain ...` is a separate command
that never talks to a daemon.

## The lifecycle

1. **Repo toolchain file.** Each repo may hold `.workingman-toolchain.yaml` at
   its root: an optional nixpkgs pin and a list of nixpkgs attributes
   ([reference](../reference/toolchain-file.md)).
2. **Merge across the workspace.** At launch the daemon loads the file of each
   repo of the task (in the task worktree), and `Merge`s them: the packages are
   the sorted union and the pin is the one any repo sets. Two different pins are
   an error. No file in any repo gives an empty spec.
3. **Image key.** The key is
   `docker.io/slimslenderslacks/toolchain-<harness>:<tag>`. The tag is the first
   12 hex characters of a sha256 over the builder schema version, the harness,
   acp-kit's `nix/IMAGE_VERSION` and the digest of the merged spec. It changes
   only when the package set, the pin, the harness, the acp-kit version or the
   schema version changes. Package order, duplicates, comments and formatting do
   not matter.
4. **Cache and registry check.** The daemon looks in its local store
   (`images.json` in the store directory) for the ref recorded as pushed, then
   asks the registry with `podman manifest inspect`. A hit means no build. A
   "manifest unknown" answer means the image does not exist; any other failure
   (network, authentication) is an error, not a reason to rebuild.
5. **Build and push.** Otherwise the daemon runs acp-kit's
   `nix/build-image --container podman` for the harness, with `--nixpkgs` and
   `--packages` when the spec has them (with no packages it builds the base
   image: nix, the bridge, no packages), then `podman push`. Builds are logged
   to `<store>/logs/<tag>.log`. Concurrent launches that need the same image
   share one build.
6. **Create the sandbox.** The resolved ref replaces the harness's image in
   `sbx create -t <ref>`. sbx pulls from a public registry, which is why the
   image is pushed to `docker.io/slimslenderslacks`.
7. **Fallback.** If anything in 2 to 6 fails (bad file, pin conflict, podman
   missing, registry or build or push failure, timeout) the daemon logs
   `runner: toolchain: harness <h>: <error>; falling back to image "<static>"`
   and launches from the static image. A launch is never worse than without the
   feature. A failed build is not recorded as pushed, so the next launch retries.

## The record-as-you-go loop

With the feature on, a task agent's prompt says its sandbox is on the nix base
image and that it may `nix profile install nixpkgs#<attr>`. An install lasts
only for that sandbox, so the agent also records each package it relies on in
the repo's `.workingman-toolchain.yaml`, with `orch toolchain add --repo <dir>
<attr>...` or by hand, and commits the file with its work. The next launch for
that repo sees a different digest, resolves a new image that already has the
package, and so the repo gradually records its own requirements.

The daemon does not rely on the agent alone. When a task agent on a toolchain
sandbox ends at `status: success`, before its gates or the commit agent, the
daemon runs `sbx exec <sandbox> nix profile list --json`, maps the entries to
nixpkgs attribute names, and drops those already in the repos' toolchain files
(which hold everything the image was built with, and whatever the agent
recorded itself) and anything not from nixpkgs (the nix and CA bundle the
image's installer put in the profile). Packages left over are appended with
`toolchain.AppendPackages` to `.workingman-toolchain.yaml` in the repo the task
changed (uncommitted changes, or a HEAD past the task's base; else the first
repo), keeping the file sorted. The file is left uncommitted in the task
worktree for the commit agent to land. For this the sandbox is kept past the
agent's exit and removed once the capture has run (unless the task has
`save_sandbox`). A failure (sandbox gone, `nix` missing, bad JSON) is logged
(`runner: toolchain: capture:`) and never fails the task. With the flag off,
or for a `toolchain: static` task, nothing is captured.

## Network routes

`nix profile install` needs egress the sandbox does not have by default. For
a dynamic task the daemon adds `sbx policy allow network` rules for
`cache.nixos.org`, `channels.nixos.org`, `github.com` and `releases.nixos.org`
after the task's own `policies:` (`planPolicies`,
`internal/runner/toolchain_launch.go`), both when it creates the sandbox and
when it reuses one. They are not written to the task file. A `toolchain: static`
task gets none of them. A launch that fell back to the static image still gets them, as the
prompt's install advice still applies.
If an install still fails on a blocked host, the prompt tells the agent to ask
the Step-Up agent for that host (`send_request` to `step-up`); the operator
approves each route, as in [messaging](../how-to/messaging.md#step-up).

## Flags

All are `orch daemon` flags and only matter in ACP mode.

| Flag | Meaning |
|---|---|
| `--dynamic-toolchains` | Turn the feature on (default `$WORKINGMAN_DYNAMIC_TOOLCHAINS=1`, else off). Off is exactly the behavior from before the feature ([above](#with-the-flag-off-nothing-changes)). |
| `--toolchain-kit-dir` | An acp-kit checkout holding `nix/build-image` (default `$WORKINGMAN_ACP_KIT`). Required with `--dynamic-toolchains`; the daemon exits at startup without it. |
| `--toolchain-podman` | The podman binary (default `$WORKINGMAN_PODMAN`, else `podman` on `PATH`). |
| `--toolchain-store` | Store and build logs (default `~/.workingman/toolchain`). |
| `--toolchain-timeout` | Bound on one launch's resolution, build and push included (default 45m) before falling back. |

`orch toolchain key|show|build [--harness claude-code|codex] [--acp-kit dir]
[--podman bin] [--store dir] [repo-dir...]` does the same resolution by hand:
`key` prints the ref, `show` also prints the merged spec and whether the image
is available, `build` ensures it exists. `orch toolchain add [--repo dir]
attr...` records packages. Note that the CLI calls the kit flag `--acp-kit`; the
daemon's `--acp-kit` is a different flag (the sbx kit).

## Per-task choice: `toolchain:`

A task file may carry an optional `toolchain:` field, `static` or `dynamic`
(anything else is rejected when the task loads):

| `toolchain:` | `--dynamic-toolchains` on | `--dynamic-toolchains` off |
|---|---|---|
| absent | dynamic (the daemon default) | static |
| `dynamic` | dynamic | static |
| `static` | static: the harness's pre-built image, no resolution | static |

The field never turns the feature on: without the daemon flag every task is
static whatever it says, and no toolchain file is read for it. With the flag on, `static` opts one task out, which
makes it possible to run tasks on both kinds of image in one plan and compare
them side by side. The planning agent's prompt describes the field, tells it
to leave it out unless a task needs the choice, and notes that it only takes
effect under `--dynamic-toolchains`. A hand-written task file can set it too.

Example plan mixing both (task files, abridged):

```yaml
# tasks/count-todos.yaml: needs rg, which the static image lacks
name: count-todos
description: Count the TODO lines with `rg` and write the count to todos.txt.
toolchain: dynamic
status: ready
attempts: 0
model: default
```

```yaml
# tasks/fix-readme.yaml: same plan, stock image as the control
name: fix-readme
description: Fix the typos in README.md.
toolchain: static
status: ready
attempts: 0
model: default
```

```yaml
# tasks/bump-version.yaml: no toolchain: the daemon default decides
name: bump-version
description: Bump the version in VERSION.
status: ready
attempts: 0
model: default
```

Each task's `resolved_harness:` shows the image it actually got.

## Prerequisites

- **podman** (it can come from nix) on the daemon host, and an acp-kit checkout
  with `nix/build-image`. The build downloads from `cache.nixos.org` and
  nixpkgs, so the build host needs that network access.
- **Registry login.** The daemon pushes with the host's podman credentials, so
  run `podman login docker.io` as the user that runs the daemon, with an
  account that can push to `slimslenderslacks`. Without it the push fails and
  launches fall back to the static images. The pushed repositories must be
  public, or sbx cannot pull them.
- The pin, if any, is a nixpkgs channel or commit. Use the same one across a
  workspace's repos.

## Troubleshooting

Look for `runner: toolchain:` lines in `daemon.log` for the reason of a
fallback, and at `<store>/logs/<tag>.log` for the build output. `orch toolchain
show` in the workspace tells what the daemon would use and if it exists.

## Testing

`internal/toolchain/e2e_test.go` drives the whole path with a fake podman and
registry: cold build, warm hit, changed package, changed harness or acp-kit
version, the base image, and each failure falling back.
