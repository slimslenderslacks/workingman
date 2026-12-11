#!/usr/bin/env bash
# bump-formula.sh — point the Homebrew formula at a new workingman release.
#
#   scripts/bump-formula.sh <formula.rb> <version> <checksums.txt>
#
# Rewrites <formula.rb> in place: the `version` line, and every platform's
# `url` and `sha256` from GoReleaser's checksums.txt. <version> may have a
# leading v (v0.1.0 and 0.1.0 are the same release, tag v0.1.0). Run by
# .github/workflows/release.yml after a release; runs fine locally too (see
# scripts/bump-formula_test.sh and docs/how-to/release.md).
#
# Formula contract. The formula (slimslenderslacks/homebrew-tap
# Formula/workingman.rb) must have exactly one top-level `version "..."`
# line, and one url+sha256 pair per platform, each in its own on_<os> /
# on_<arch> block:
#
#   version "0.1.0"
#
#   on_macos do
#     on_arm do
#       url "https://github.com/slimslenderslacks/workingman/releases/download/v0.1.0/workingman_0.1.0_darwin_arm64.tar.gz"
#       sha256 "<64 hex>"
#     end
#     on_intel do
#       url ".../workingman_0.1.0_darwin_amd64.tar.gz"
#       sha256 "<64 hex>"
#     end
#   end
#
#   on_linux do
#     on_arm do   ... linux_arm64 ...
#     on_intel do ... linux_amd64 ...
#   end
#
# on_macos/on_linux pick the OS (darwin/linux) and on_arm/on_intel the arch
# (arm64/amd64); the url line comes first and its sha256 line follows it
# before the next url. The script rebuilds each url from the platform, so the
# old url's value does not matter. There must be no other `url` lines
# (resource/head blocks). Every platform the formula lists must be in
# checksums.txt; platforms the formula omits are ignored. The archive name
# matches the name_template in .goreleaser.yaml.
#
# RELEASE_URL_BASE overrides the download base (default
# https://github.com/slimslenderslacks/workingman/releases/download).
set -euo pipefail

usage() {
  echo "usage: $0 <formula.rb> <version> <checksums.txt>" >&2
  exit 2
}

[ $# -eq 3 ] || usage
case "$1" in -h | --help) usage ;; esac

formula="$1"
version="${2#v}"
checksums="$3"
base="${RELEASE_URL_BASE:-https://github.com/slimslenderslacks/workingman/releases/download}"

[ -f "$formula" ] || { echo "bump-formula: no such formula: $formula" >&2; exit 1; }
[ -f "$checksums" ] || { echo "bump-formula: no such checksums file: $checksums" >&2; exit 1; }
if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$'; then
  echo "bump-formula: not a semver version: $2" >&2
  exit 1
fi

tmp="$(mktemp "${formula}.XXXXXX")"
trap 'rm -f "$tmp"' EXIT

awk -v version="$version" -v base="$base" -v checksums="$checksums" '
  function fail(msg) {
    printf "bump-formula: %s:%d: %s\n", FILENAME, FNR, msg > "/dev/stderr"
    failed = 1
    exit 1
  }
  function indent(line) {
    match(line, /^[ \t]*/)
    return substr(line, 1, RLENGTH)
  }
  BEGIN {
    while ((getline line < checksums) > 0) {
      n = split(line, f, /[ \t]+/)
      # No {64}: older mawk has no interval expressions.
      if (n >= 2 && length(f[1]) == 64 && f[1] ~ /^[0-9a-f]+$/) sum[f[2]] = f[1]
    }
    close(checksums)
  }
  /^[ \t]*on_macos do[ \t]*$/ { os = "darwin"; arch = "" }
  /^[ \t]*on_linux do[ \t]*$/ { os = "linux"; arch = "" }
  /^[ \t]*on_arm do[ \t]*$/   { arch = "arm64" }
  /^[ \t]*on_intel do[ \t]*$/ { arch = "amd64" }
  /^[ \t]*version[ \t]+"[^"]*"[ \t]*$/ {
    versions++
    print indent($0) "version \"" version "\""
    next
  }
  /^[ \t]*url[ \t]+"/ {
    if (os == "" || arch == "") fail("url outside an on_macos/on_linux + on_arm/on_intel block")
    if (pending != "") fail("url for " pending " has no sha256 line")
    platform = os "_" arch
    if (platform in seen) fail("second url for " platform)
    seen[platform] = 1
    archive = "workingman_" version "_" platform ".tar.gz"
    if (!(archive in sum)) fail(archive " is not in " checksums)
    print indent($0) "url \"" base "/v" version "/" archive "\""
    pending = platform
    next
  }
  /^[ \t]*sha256[ \t]+"/ {
    if (pending == "") fail("sha256 line without a url before it")
    print indent($0) "sha256 \"" sum["workingman_" version "_" pending ".tar.gz"] "\""
    pending = ""
    arch = ""
    updated++
    next
  }
  { print }
  END {
    if (failed) exit 1
    if (pending != "") fail("url for " pending " has no sha256 line")
    if (versions != 1) fail("expected one version line, found " versions + 0)
    if (updated == 0) fail("no url/sha256 pairs found")
  }
' "$formula" >"$tmp"

# Keep the formula's mode (mktemp creates 0600).
chmod "$(stat -c %a "$formula" 2>/dev/null || stat -f %Lp "$formula")" "$tmp"
mv "$tmp" "$formula"
trap - EXIT
echo "bump-formula: $formula -> $version"
