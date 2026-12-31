# Build and register a tool chain image

A tool chain image is the ACP sandbox image plus a language tool chain (a
JDK and Maven, Node and pnpm, a Python with uv). Registered as a harness, it
lets a project or a task run its agents in a sandbox that can build and test
the code it is working on.

**workingman does not build, publish or own these hand-maintained images.**
(The separate [dynamic toolchains](../explanation/dynamic-toolchains.md)
feature, off by default, does build and push per-workspace nix images for the
built-in harnesses; it does not apply to harnesses registered here.) They are
maintained outside workingman: in acp-kit, which owns the base image and its
`IMAGE_VERSION`, or in another repo's CI. workingman consumes them the way it
consumes `--acp-image`. It provides the contract below, the registry entry
that names an image, and `orch harness check` to test one. There is no
`orch harness build` or push step. The design is
[agent-extensibility I.3](../proposals/agent-extensibility.md#i3-building-and-publishing-images).

This page has two halves: [the image contract](#the-image-contract), for
whoever maintains the image, and [registering and choosing it](#register-the-image),
for whoever runs the daemon.

## The image contract

### Derive from the ACP base image

```dockerfile
ARG IMAGE_VERSION=0.90.0
FROM slimslenderslacks/claude-code-acp:${IMAGE_VERSION}
```

The base image carries everything workingman's preflights rely on:
`claude-acp-client` (the ACP entrypoint, which registers `okta-gateway` and
removes `mcp-gateway`), the interactive `claude` shim that does the same, and
the `agent` user ([sandbox-image.md](sandbox-image.md)). Deriving from it
keeps all of that. For a codex harness, derive from the codex image
(`docker.io/slimslenderslacks/codex-acp:<version>`, `--codex-image`) instead.

Do not change `ENTRYPOINT` (`tini --`), `CMD`, `WORKDIR` or the base's `ENV`
except to prepend to `PATH`. Do not reinstall or wrap `claude-acp-client` or
`claude`. Check what the base already ships before adding a tool: 0.90.0
already has a JDK, Node and Python, so a tool chain image mostly pins a
different version or adds build tools.

```sh
docker run --rm --entrypoint sh slimslenderslacks/claude-code-acp:0.90.0 \
  -c 'java -version; node --version; python3 --version'
```

### Install as root, then return to the sandbox user

The base image runs as `agent` (uid 1000, in `sudo`). Switch to `root` to
install, and end the Dockerfile with `USER agent`. The agent's config,
`~/.local/bin` and the worktree it writes to all belong to `agent`; an image
left on `root` breaks that ownership.

### Put `PATH` and tool environment in `ENV`

Agents and `orch harness check` see the image's `ENV`. They do not run a
login shell: the check runs `sbx exec <sandbox> -- sh -c …`, and the agent's
Bash tool sources `BASH_ENV` (`/etc/sandbox-persistent.sh`), not
`/etc/profile.d`. So:

- Set `PATH`, `JAVA_HOME` and the like with `ENV`, prepending to the base's
  `PATH`. Or put the binaries (or symlinks to them) in `/usr/local/bin`.
- Also writing them to a script in `/etc/profile.d` is fine, so a login shell
  (`bash -l`) sees the same, but a script there alone is not enough: it is
  invisible to `sh -c`, and the tool check reports the tool as "not on PATH".
- Do not write to `/etc/sandbox-persistent.sh`. It is empty in the image;
  workingman appends the sandbox's MCP gateway environment to it at runtime.
- Use architecture-independent paths. The sandbox runtime may be arm64 or
  amd64, so use a stable symlink (as `/opt/jdk` below) rather than a path
  with `-arm64` or `-amd64` in it.

### Do not bake a CA or proxy settings

Do not copy a corporate CA, the sbx proxy CA, or `HTTP(S)_PROXY` values into
the image. sbx installs its proxy CA when it creates a sandbox, and workingman
installs the laptop's extra CA (`--extra-ca-certs`) on every launch, into the
system store with `update-ca-certificates`
([custom-ca.md](custom-ca.md)). An image is shared across laptops; a CA is
per laptop and is reissued.

What the image should do is make its tool chain read the system store:

- curl, git, node and Python `requests` already do (`SSL_CERT_FILE`,
  `NODE_EXTRA_CA_CERTS` and `REQUESTS_CA_BUNDLE` point at
  `/etc/ssl/certs/ca-certificates.crt`).
- Java reads `/etc/ssl/certs/java/cacerts`, which `update-ca-certificates`
  only regenerates through the `ca-certificates-java` hook. The Ubuntu JDK
  packages install it. A JDK from a tarball needs `ca-certificates-java`
  installed and `JAVA_HOME/lib/security/cacerts` linked to that file.
- A tool with its own bundle (a pinned `certifi`, say) should be pointed at
  the system bundle, not given a copy.

Network access at runtime goes through the sbx proxy and its policy: a build
that fetches from Maven Central or the npm registry needs those hosts allowed
for the sandbox (the task's `policies:`). That is configuration, not part of
the image.

### Example: JDK 21 and Maven

```dockerfile
ARG IMAGE_VERSION=0.90.0
FROM slimslenderslacks/claude-code-acp:${IMAGE_VERSION}

USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends openjdk-21-jdk-headless maven \
 && rm -rf /var/lib/apt/lists/* \
 && ln -s "/usr/lib/jvm/java-21-openjdk-$(dpkg --print-architecture)" /opt/jdk
ENV JAVA_HOME=/opt/jdk \
    PATH=/opt/jdk/bin:$PATH
USER agent
```

The `ENV PATH` line matters here: the base's default `java` is a newer JDK,
and only the prepended `PATH` makes `java` and `mvn` use JDK 21.

### Tag it `<base IMAGE_VERSION>-<toolchain>`, and give every rebuild a new tag

Tag the image with the base's `IMAGE_VERSION` and the tool chain, for
example `ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21`, so a base bump is
visible in the tag.

Sandboxes are created with `sbx create … -t <image> --pull missing`
([Loading the image](../explanation/mcp-gateway.md#loading-the-image)), which
pulls only a tag the sandbox runtime does not have yet. **A rebuilt image
must get a new tag** (`0.90.0-jdk21.2`, or a date or build number suffix):
re-pushing a tag leaves every laptop that already pulled it on the old image.
A digest (`image@sha256:…`) is fine too. The registry warns about `latest` or
no tag (`harness_registry_warning`, also printed by `orch harness ls`).

### Publish it where `sbx create -t` can pull from

Docker Hub, GHCR, or a private registry the sandbox runtime can reach. The
sandbox runtime has its own image store, separate from the host's docker. To
try a locally built image before publishing it, load it there:

```sh
docker build -t ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21 .
docker save ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21 -o /tmp/java.tar
sbx template load /tmp/java.tar
sbx template ls
```

## Register the image

Add an entry to the harness registry file, by default
`~/.config/workingman/harnesses.yaml` (`$XDG_CONFIG_HOME/workingman/harnesses.yaml`
when that is set; `orch daemon --harnesses-file` for another path):

```yaml
harnesses:
  - name: claude-acp-java
    agent: claude
    image: ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21
    description: >
      Claude Code with JDK 21 and Maven. Use for Java repos.
    tools: [java, mvn]
```

| Field | Meaning |
|---|---|
| `name` | Required. Kebab-case, unique, and not a built-in (`claude-acp`, `codex-acp`). The name a project or task `harness:` uses. |
| `agent` | Required. `claude` or `codex`: the ACP client the image runs. A new tool chain is a new image for one of these, not a new agent. |
| `image` | Required. The image `sbx create -t` uses. |
| `kit` | Optional. `none` (the default) layers no kit; `inherit` layers the daemon's `--acp-kit`; anything else is a kit reference. Leave it out: a kit's install step rewrites `claude-acp-client`, so an older kit undoes the image's. A codex entry takes no kit. |
| `description` | Optional. Shown to the concierge in `choices.json`, so say what the image is for. |
| `tools` | Optional. Commands the image adds. `orch harness check` verifies each resolves on `PATH`; the concierge sees the list. |
| `prewarm` | Optional, default `true`. `false` keeps the daemon from pulling the image at startup (for a large, rarely used image). |
| `role_hook` | Optional, default from the agent (`true` for both). Whether the agent's attach arguments can carry role instructions. |

Unknown keys are errors. The daemon re-reads the file when it changes, so a
new entry or a new tag needs no restart. A file that fails to parse or
validate is logged as `harness_registry_invalid` in the audit log and the last
good entries are kept; a missing file adds nothing. The registry is only used
in ACP mode (`--acp-image` or `--acp-kit`).

A new image version is a new tag and an edit of `image:`. Sandboxes created
from the old image are recreated on their next launch, because the image
recorded for a reused sandbox no longer matches. Each task runs in its own
worktree bind mount, so no work is lost.

### Prewarm

With `--prewarm-image` (the default; `WORKINGMAN_PREWARM_IMAGE=0` turns it
off), the daemon, once at startup and in the background, pulls every registry
image that `sbx template ls` does not list, one at a time, so the first launch
does not wait for the pull. An entry added while the daemon runs is pulled by
its first launch (or check), or by the next daemon start.

## Check it: `orch harness ls` and `orch harness check`

```sh
orch harness ls
```

```
NAME             AGENT   IMAGE                                           KIT  TOOLS     PREWARM  LAST CHECK
claude-acp       claude  slimslenderslacks/claude-code-acp:0.90.0        -    -         cached   ok 3h0m0s ago
codex-acp        codex   docker.io/slimslenderslacks/codex-acp:0.1.0     -    -         cached   never
claude-acp-java  claude  ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21  -    java,mvn  missing  never
```

`PREWARM` is `cached` (in the sandbox runtime's store), `missing` (the next
prewarm or launch pulls it), `off` (`prewarm: false`) or `no image` (the stock
template). An entry that cannot launch is listed with its error below the
table. `--json` prints the rows as JSON.

```sh
orch harness check claude-acp-java
```

This creates a throwaway sandbox (`orch-check-<hash>`) from the entry with
`--pull missing`, runs acp-wrapper's preflights in it, prints one line per
step, and removes the sandbox, also when a step fails. The steps:

| Step | Checks |
|---|---|
| `create` | `sbx create` from the image (and kit) succeeds. The first check of an image pulls it. |
| `extra_ca` | The `--extra-ca-certs` bundle installs into the system trust store. Skipped when none is configured. |
| `entrypoint` | `claude-acp-client` (`codex-acp-client` for codex) is on `PATH`. |
| `tool:<name>` | Each `tools` entry resolves on `PATH` (`command -v` in `sh -c`, so only `ENV` and `/usr/local/bin`, not `/etc/profile.d`). |
| `okta_gateway` | The entrypoint registers `okta-gateway` at a gateway minted for the sandbox and the stock `mcp-gateway` is gone (the `--require-okta-gateway` logic). Skipped without `--mcp-gateway-url` / `$WORKINGMAN_MCP_GATEWAY_URL`. |

It exits 0 when every step passed, 1 when one failed, 2 for an unknown name.
The result is stored under `harness-checks` beside the sessions root
(`~/.workingman/harness-checks`) and shown in `orch harness ls`'s `LAST CHECK`.

Both commands take `--acp-image`, `--acp-kit`, `--extra-ca-certs` and
`--sessions-root` from the running daemon's state snapshot, so they see what
the daemon launches with; `--harnesses-file`, `--codex-image`, `--sbx` and the
others override. `orch harness <subcommand> -h` lists them.

## Choose it for a project or a task

Name the harness in `project.yaml` to make it the default for that project's
agents:

```yaml
harness: claude-acp-java
```

Task and commit agents, planning and the wolf then run in that image. A task
that needs a different tool chain sets its own `harness:` in its task file,
which wins over the project's; its commit agent runs in the same harness, so
`verify:` builds on the task's tool chain. Review, archive and the daemon's
persistent agents keep the default, `claude-acp`. The full precedence and the
validation rules are in
[project-yaml.md § `harness:`](../reference/project-yaml.md#harness).

Names are checked before anything launches. An unknown name blocks the
project with the reason (`planning_harness_error` or
`taskgraph_harness_error`), and the API's task edit refuses one. Fix the name
or add the entry; `orch harness ls` lists what the daemon knows.

The concierge sees every registry entry, with its `description` and `tools`,
in `choices.json`, and can open an interactive sandbox from any of them.

`resolved_harness:` in the task file records the image the task's sandbox was
actually created from.

## Let agents record the packages they need

This only happens with `--dynamic-toolchains`. Without it agents get no
toolchain instructions and the daemon reads no toolchain file: the static image
(or the image you registered above) is used as is.

With `--dynamic-toolchains`, a task agent's prompt tells it that the sandbox
runs on the nix base image: it may `nix profile install nixpkgs#<attr>` what
it needs, and must record each such package in `.workingman-toolchain.yaml`
at the root of the repo the package concerns, committed with the task's work.
`orch toolchain add [--repo dir] attr...` does that edit through
`toolchain.AppendPackages`, so the file stays validated, sorted and
deduplicated; the agent may also edit the file by hand.

This is the intended loop: the task's commit changes the file, its digest
changes, and the next launch for that repo resolves a new image that already
has the packages. Repos accumulate their own requirements and nobody installs
the same tool twice.

## A changed toolchain file means a new image tag

The image tag is a digest of the merged package set (and nixpkgs pin), the
harness, the acp-kit version and the builder schema version. Change
`.workingman-toolchain.yaml` in any repo of the project and the next launch
resolves a different tag
(`docker.io/slimslenderslacks/toolchain-claude-code:<tag>`); an unchanged file
gives the same tag, and package order or duplicates across repos do not matter.

The daemon reads each repo's file from the directory the agent runs in: the
task's own worktree (`<shared>/.worktrees/<task>/<repo>`). A worktree is cut
from the shared branch when the task first starts, so a task sees a toolchain
commit only if it was integrated before the task started. A task already
running, or a retry that reuses its worktree, keeps the file it was cut with.

### Where to look in the daemon log

Every launch logs lines prefixed `runner: toolchain:`:

- `on for harness …` or, when the feature is not in effect, why not
  (`WARN … dynamic toolchains are off`, `toolchain: static`, a harnesses-file
  entry that takes its own image);
- one line per repo directory: `<dir>: found .workingman-toolchain.yaml:
  nixpkgs=… packages=[…]` or `no .workingman-toolchain.yaml`; a repo whose
  directory is missing is a `WARN`;
- `merged: … packages=[…] digest=…`, the union the image is built from;
- `key <tag> (found in the registry | built and pushed) …; image "<ref>"
  replaces "<static image>"`.

Any fallback to the static image is logged at `WARN` with its reason. The image
the sandbox was created from is the task's `resolved_harness:`; if that is
still the static image although the file changed, search the log for
`runner: toolchain: WARN`.
