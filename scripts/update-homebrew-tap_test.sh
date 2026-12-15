#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -eu

script="./scripts/update-homebrew-tap.sh"
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/canary-homebrew-tap-test.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

make_sums() {
  ver=$1
  out_file=$2
  cat >"$out_file" <<EOF
1111111111111111111111111111111111111111111111111111111111111111  canary-${ver}-darwin-arm64.tar.gz
aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  canary-trading-${ver}-darwin-arm64.tar.gz
2222222222222222222222222222222222222222222222222222222222222222  canary-${ver}-darwin-amd64.tar.gz
bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  canary-trading-${ver}-darwin-amd64.tar.gz
3333333333333333333333333333333333333333333333333333333333333333  canary-${ver}-linux-amd64.tar.gz
4444444444444444444444444444444444444444444444444444444444444444  canary-${ver}-linux-arm64.tar.gz
EOF
}

make_sums v3.54.0 "$tmpdir/SHA256SUMS"

out=$("$script" v3.54.0 --dry-run --sums-file "$tmpdir/SHA256SUMS")

printf '%s\n' "$out" | grep -Fq 'version "3.54.0"'
printf '%s\n' "$out" | grep -Fq 'sha256 "1111111111111111111111111111111111111111111111111111111111111111"'
printf '%s\n' "$out" | grep -Fq 'sha256 "2222222222222222222222222222222222222222222222222222222222222222"'
printf '%s\n' "$out" | grep -Fq 'sha256 "3333333333333333333333333333333333333333333333333333333333333333"'
printf '%s\n' "$out" | grep -Fq 'sha256 "4444444444444444444444444444444444444444444444444444444444444444"'
if printf '%s\n' "$out" | grep -Eq 'aaaaaaaaaaaaaaaa|bbbbbbbbbbbbbbbb|canary-trading-v'; then
  echo "FAIL: trading tarball leaked into formula" >&2
  exit 1
fi

# Reject prerelease tags by default; skip cleanly with --skip-if-older
if "$script" v3.54.0-rc.1 --dry-run --sums-file "$tmpdir/SHA256SUMS" >/dev/null 2>&1; then
  echo "FAIL: prerelease tag was accepted without --skip-if-older" >&2
  exit 1
fi
"$script" --skip-if-older v3.54.0-rc.1 >/dev/null

# Reject missing architecture checksum
grep -v 'linux-arm64' "$tmpdir/SHA256SUMS" >"$tmpdir/SHA256SUMS.missing"
if "$script" v3.54.0 --dry-run --sums-file "$tmpdir/SHA256SUMS.missing" >/dev/null 2>&1; then
  echo "FAIL: incomplete SHA256SUMS was accepted" >&2
  exit 1
fi

# End-to-end test against a local bare tap repo: update, idempotency, downgrade guard
git init --bare -b main "$tmpdir/tap.git" >/dev/null 2>&1
git clone --quiet "$tmpdir/tap.git" "$tmpdir/seed"
mkdir -p "$tmpdir/seed/Formula"
make_sums v3.53.3 "$tmpdir/SHA256SUMS.prev"
"$script" v3.53.3 --dry-run --sums-file "$tmpdir/SHA256SUMS.prev" >"$tmpdir/seed/Formula/canary.rb"
git -C "$tmpdir/seed" config user.email "test@example.com"
git -C "$tmpdir/seed" config user.name "Test"
git -C "$tmpdir/seed" add Formula/canary.rb
git -C "$tmpdir/seed" commit -m "Seed v3.53.3" >/dev/null
git -C "$tmpdir/seed" push -u origin main >/dev/null 2>&1

export GIT_AUTHOR_NAME="Test" GIT_AUTHOR_EMAIL="test@example.com"
export GIT_COMMITTER_NAME="Test" GIT_COMMITTER_EMAIL="test@example.com"

# Upgrade 3.53.3 -> 3.54.0
"$script" --skip-if-older --tap-remote "$tmpdir/tap.git" --sums-file "$tmpdir/SHA256SUMS" v3.54.0 >/dev/null
commits_after_upgrade=$(git --git-dir="$tmpdir/tap.git" rev-list --count main)
[ "$commits_after_upgrade" -eq 2 ]

# Idempotent re-run at 3.54.0 makes no extra commit
"$script" --skip-if-older --tap-remote "$tmpdir/tap.git" --sums-file "$tmpdir/SHA256SUMS" v3.54.0 >/dev/null
commits_after_rerun=$(git --git-dir="$tmpdir/tap.git" rev-list --count main)
[ "$commits_after_rerun" -eq 2 ]

# Older release (e.g. v2.8.6 maintenance cut) skips cleanly with --skip-if-older
make_sums v2.8.6 "$tmpdir/SHA256SUMS.v2"
"$script" --skip-if-older --tap-remote "$tmpdir/tap.git" --sums-file "$tmpdir/SHA256SUMS.v2" v2.8.6 >/dev/null
commits_after_v2=$(git --git-dir="$tmpdir/tap.git" rev-list --count main)
[ "$commits_after_v2" -eq 2 ]
git --git-dir="$tmpdir/tap.git" show main:Formula/canary.rb | grep -Fq 'version "3.54.0"'

# Without --skip-if-older, downgrade fails closed
if "$script" --tap-remote "$tmpdir/tap.git" --sums-file "$tmpdir/SHA256SUMS.v2" v2.8.6 >/dev/null 2>&1; then
  echo "FAIL: downgrade was allowed without --skip-if-older" >&2
  exit 1
fi

echo "update-homebrew-tap_test: OK"
