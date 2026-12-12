#!/usr/bin/env bash
# bump-formula_test.sh — exercise scripts/bump-formula.sh against a fixture
# formula in the contract's shape. Run by `task release:check`.
# VERBOSE=1 prints the expected failures' messages.
set -euo pipefail

HERE="$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
bump="$HERE/bump-formula.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

sum() { printf '%064d' "$1"; }

cat >"$tmp/checksums.txt" <<EOF
$(sum 1)  workingman_0.2.0_darwin_amd64.tar.gz
$(sum 2)  workingman_0.2.0_darwin_arm64.tar.gz
$(sum 3)  workingman_0.2.0_linux_amd64.tar.gz
$(sum 4)  workingman_0.2.0_linux_arm64.tar.gz
EOF

cat >"$tmp/workingman.rb" <<'EOF'
class Workingman < Formula
  desc "Orchestrator for coding agents in sandboxes"
  homepage "https://github.com/slimslenderslacks/workingman"
  version "0.1.0"

  on_macos do
    on_arm do
      url "https://github.com/slimslenderslacks/workingman/releases/download/v0.1.0/workingman_0.1.0_darwin_arm64.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
    end
    on_intel do
      url "https://github.com/slimslenderslacks/workingman/releases/download/v0.1.0/workingman_0.1.0_darwin_amd64.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/slimslenderslacks/workingman/releases/download/v0.1.0/workingman_0.1.0_linux_arm64.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
    end
    on_intel do
      url "https://github.com/slimslenderslacks/workingman/releases/download/v0.1.0/workingman_0.1.0_linux_amd64.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
    end
  end

  def install
    bin.install "orch"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/orch version")
  end
end
EOF
cp "$tmp/workingman.rb" "$tmp/orig.rb"

# Happy path: a v-prefixed version, every platform rewritten.
"$bump" "$tmp/workingman.rb" v0.2.0 "$tmp/checksums.txt" >/dev/null
dl=https://github.com/slimslenderslacks/workingman/releases/download/v0.2.0
grep -q '^  version "0.2.0"$' "$tmp/workingman.rb" || fail "version not bumped"
while read -r platform n; do
  grep -A1 -F "url \"$dl/workingman_0.2.0_$platform.tar.gz\"" "$tmp/workingman.rb" |
    grep -q "sha256 \"$(sum "$n")\"" || fail "$platform url/sha256 not rewritten"
done <<EOF
darwin_arm64 2
darwin_amd64 1
linux_arm64 4
linux_amd64 3
EOF
[ "$(grep -c 0.1.0 "$tmp/workingman.rb")" = 0 ] || fail "0.1.0 left behind"
diff <(grep -v -e url -e sha256 -e '^  version' "$tmp/orig.rb") \
  <(grep -v -e url -e sha256 -e '^  version' "$tmp/workingman.rb") ||
  fail "lines other than version/url/sha256 changed"

# Idempotent.
cp "$tmp/workingman.rb" "$tmp/once.rb"
"$bump" "$tmp/workingman.rb" 0.2.0 "$tmp/checksums.txt" >/dev/null
cmp -s "$tmp/once.rb" "$tmp/workingman.rb" || fail "second run changed the formula"

# expect_fail NAME FORMULA [VERSION [CHECKSUMS]]: the bump must fail and
# leave FORMULA alone.
expect_fail() {
  cp "$2" "$tmp/before.rb"
  if "$bump" "$2" "${3:-0.2.0}" "${4:-$tmp/checksums.txt}" 2>"$tmp/err"; then
    fail "$1: bump succeeded"
  fi
  cmp -s "$tmp/before.rb" "$2" || fail "$1: formula modified"
  [ -n "${VERBOSE:-}" ] && sed "s/^/  $1: /" "$tmp/err" >&2
  :
}

cp "$tmp/orig.rb" "$tmp/f.rb"
grep -v linux_arm64 "$tmp/checksums.txt" >"$tmp/partial.txt"
expect_fail "platform missing from checksums" "$tmp/f.rb" 0.2.0 "$tmp/partial.txt"

expect_fail "bad version" "$tmp/f.rb" latest

sed 's|^  version "0.1.0"$|&\n  url "https://example.com/x.tar.gz"|' "$tmp/orig.rb" >"$tmp/f.rb"
expect_fail "url outside a platform block" "$tmp/f.rb"

awk '/sha256/ && !done { done = 1; next } { print }' "$tmp/orig.rb" >"$tmp/f.rb"
expect_fail "url without sha256" "$tmp/f.rb"

# Linux-less formula: only the platforms it lists are touched.
awk '/^  on_linux do$/ { skip = 1 } !skip { print } skip && /^  end$/ { skip = 0 }' \
  "$tmp/orig.rb" >"$tmp/f.rb"
"$bump" "$tmp/f.rb" 0.2.0 "$tmp/checksums.txt" >/dev/null
grep -q darwin_arm64 "$tmp/f.rb" || fail "macOS-only formula: darwin not bumped"
if grep -q linux "$tmp/f.rb"; then fail "macOS-only formula: linux added"; fi

echo "bump-formula: ok"
