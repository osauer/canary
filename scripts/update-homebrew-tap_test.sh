#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -eu

script="./scripts/update-homebrew-tap.sh"
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/canary-homebrew-tap-test.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

cat >"$tmpdir/SHA256SUMS" <<'EOF'
1111111111111111111111111111111111111111111111111111111111111111  canary-v3.54.0-darwin-arm64.tar.gz
aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  canary-trading-v3.54.0-darwin-arm64.tar.gz
2222222222222222222222222222222222222222222222222222222222222222  canary-v3.54.0-darwin-amd64.tar.gz
bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  canary-trading-v3.54.0-darwin-amd64.tar.gz
3333333333333333333333333333333333333333333333333333333333333333  canary-v3.54.0-linux-amd64.tar.gz
4444444444444444444444444444444444444444444444444444444444444444  canary-v3.54.0-linux-arm64.tar.gz
EOF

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

# Reject prerelease tags
if "$script" v3.54.0-rc.1 --dry-run --sums-file "$tmpdir/SHA256SUMS" >/dev/null 2>&1; then
  echo "FAIL: prerelease tag was accepted" >&2
  exit 1
fi

# Reject missing architecture checksum
grep -v 'linux-arm64' "$tmpdir/SHA256SUMS" >"$tmpdir/SHA256SUMS.missing"
if "$script" v3.54.0 --dry-run --sums-file "$tmpdir/SHA256SUMS.missing" >/dev/null 2>&1; then
  echo "FAIL: incomplete SHA256SUMS was accepted" >&2
  exit 1
fi

echo "update-homebrew-tap_test: OK"
