# Cut a release

For maintainers. Pushing a `v*` tag builds the prebuilt archives, publishes
them as a GitHub release of slimslenderslacks/workingman, and points the
Homebrew formula (`brew install slimslenderslacks/tap/workingman`) at them.

## One-time setup: the tap token

The workflow pushes to a different repository, which the default
`GITHUB_TOKEN` cannot write. Create a token that can:

* a fine-grained personal access token with access to
  **slimslenderslacks/homebrew-tap** only and **Contents: Read and write**
  (or a classic token with `repo` scope), then
* store it as the repository secret **`HOMEBREW_TAP_GITHUB_TOKEN`** on
  slimslenderslacks/workingman:

  ```bash
  gh secret set HOMEBREW_TAP_GITHUB_TOKEN --repo slimslenderslacks/workingman
  ```

The release itself uses the workflow's own `GITHUB_TOKEN`; nothing else is needed.
When the token expires, only the formula bump fails (see [If the bump fails](#if-the-bump-fails)).

## Tag a release

From an up-to-date `main` that passes CI:

```bash
git tag -a v0.2.0 -m "workingman 0.2.0"
git push origin v0.2.0
```

The version is the tag without its `v`. A tag with a pre-release suffix
(`v0.2.0-rc.1`) is published as a GitHub pre-release and does **not** bump
the formula.

## What the workflow does

[.github/workflows/release.yml](../../.github/workflows/release.yml) runs on the tag:

1. **release**: checks out the full history, sets up Go from `go.mod`, runs
   `task test`, then GoReleaser ([.goreleaser.yaml](../../.goreleaser.yaml))
   publishes the release. GoReleaser:
   * builds orch, acp-wrapper, post-office and op-read with `CGO_ENABLED=0` for
     darwin/arm64, darwin/amd64, linux/arm64 and linux/amd64, stamping
     `main.version`, `main.commit` and `main.date` (what `orch version` prints);
   * packs one flat `workingman_<version>_<os>_<arch>.tar.gz` per platform with
     the four binaries, the host scripts (`start.sh`, `start-okta.sh`,
     `start-personal.sh`, `ssh-agent-helper.sh`, `check-signing.sh`,
     `check-ca.sh`, `sbx-create.sh`, `sbx-rm.sh`),
     `launchd/com.workingman.post-office.plist`, `examples/` and `README.md`;
   * writes `checksums.txt` (sha256) and a changelog from the commits since the
     previous tag.
2. **bump-formula** (skipped for pre-releases): checks out
   slimslenderslacks/homebrew-tap's `main` with `HOMEBREW_TAP_GITHUB_TOKEN`, runs
   [scripts/bump-formula.sh](../../scripts/bump-formula.sh) to rewrite
   `version` and each platform's `url`/`sha256` in `Formula/workingman.rb` from
   `checksums.txt`, and pushes a `workingman <version>` commit to `main`.

The formula's layout is a contract with the bump script: one `version` line,
and a `url` line followed by a `sha256` line inside an `on_macos`/`on_linux` and
`on_arm`/`on_intel` block per platform. The header of `scripts/bump-formula.sh`
gives the exact shape. The script fails without touching the formula if the
formula has any other `url` line, or lists a platform with no archive.

## Try it locally

Needs GoReleaser v2 (`brew install goreleaser`, or
`go install github.com/goreleaser/goreleaser/v2@latest`):

```bash
task release:check      # goreleaser check + scripts/bump-formula_test.sh
task release:snapshot   # build every archive into dist/, publish nothing
tar tzf dist/workingman_*_darwin_arm64.tar.gz
```

Snapshot versions look like `0.2.1-next`. To check a bump against a
tap checkout:

```bash
scripts/bump-formula.sh ../homebrew-tap/Formula/workingman.rb v0.2.0 dist/checksums.txt
```

## If the bump fails

The release is already published, so do not re-tag. Fix the cause (an expired
token, or a formula that no longer matches the contract) and either re-run the
**bump-formula** job from the workflow run, or bump by hand:

```bash
gh release download v0.2.0 --repo slimslenderslacks/workingman --pattern checksums.txt
scripts/bump-formula.sh ../homebrew-tap/Formula/workingman.rb v0.2.0 checksums.txt
# then commit and push in the tap
```
