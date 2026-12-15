#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# update-homebrew-tap.sh — regenerate Formula/canary.rb in osauer/homebrew-tap
# from a published Canary release's SHA256SUMS (standard binary only, never
# canary-trading).
#
# Usage:
#   ./scripts/update-homebrew-tap.sh vX.Y.Z [--dry-run] [--tap-repo OWNER/REPO] [--sums-file PATH]
set -eu

usage() {
  echo "usage: $0 vX.Y.Z [--dry-run] [--tap-repo osauer/homebrew-tap] [--sums-file path/to/SHA256SUMS]" >&2
}

tag=${1:-}
[ -n "$tag" ] || {
  usage
  exit 1
}
shift

dry_run=0
tap_repo="osauer/homebrew-tap"
source_repo="osauer/canary"
sums_file=""

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run)
      dry_run=1
      shift
      ;;
    --tap-repo)
      [ $# -ge 2 ] || { usage; exit 1; }
      tap_repo=$2
      shift 2
      ;;
    --sums-file)
      [ $# -ge 2 ] || { usage; exit 1; }
      sums_file=$2
      shift 2
      ;;
    *)
      echo "update-homebrew-tap: unknown argument '$1'" >&2
      usage
      exit 1
      ;;
  esac
done

# Reject prereleases or malformed tags: Homebrew stable tracks stable vX.Y.Z only.
if ! printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo "update-homebrew-tap: stable release tag vX.Y.Z required (got '$tag')" >&2
  exit 1
fi
version=${tag#v}

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/canary-homebrew-tap.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

if [ -n "$sums_file" ]; then
  [ -r "$sums_file" ] || {
    echo "update-homebrew-tap: cannot read sums file '$sums_file'" >&2
    exit 1
  }
  cp "$sums_file" "$tmpdir/SHA256SUMS"
else
  gh release download "$tag" \
    --repo "$source_repo" \
    --pattern 'SHA256SUMS' \
    --dir "$tmpdir" >/dev/null
fi

sha_for() {
  asset=$1
  sha=$(awk -v target="$asset" '$2 == target { print $1; exit }' "$tmpdir/SHA256SUMS")
  if ! printf '%s\n' "$sha" | grep -Eq '^[0-9a-f]{64}$'; then
    echo "update-homebrew-tap: missing or invalid SHA-256 for $asset in SHA256SUMS" >&2
    exit 1
  fi
  printf '%s' "$sha"
}

sha_darwin_arm64=$(sha_for "canary-${tag}-darwin-arm64.tar.gz")
sha_darwin_amd64=$(sha_for "canary-${tag}-darwin-amd64.tar.gz")
sha_linux_arm64=$(sha_for "canary-${tag}-linux-arm64.tar.gz")
sha_linux_amd64=$(sha_for "canary-${tag}-linux-amd64.tar.gz")

formula="$tmpdir/canary.rb"
cat >"$formula" <<EOF
class Canary < Formula
  desc "Local Interactive Brokers (IBKR) MCP server, risk-desk CLI and daemon"
  homepage "https://osauer.dev/canary/"
  version "${version}"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-darwin-arm64.tar.gz"
      sha256 "${sha_darwin_arm64}"
    else
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-darwin-amd64.tar.gz"
      sha256 "${sha_darwin_amd64}"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-linux-arm64.tar.gz"
      sha256 "${sha_linux_arm64}"
    else
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-linux-amd64.tar.gz"
      sha256 "${sha_linux_amd64}"
    end
  end

  def install
    bin.install "canary"
  end

  def caveats
    <<~EOS
      This formula installs the standard Canary binary (never canary-trading).
      Requires IB Gateway 10.37+ or TWS running locally with API socket access enabled.

      Quick start:
        canary status
        canary brief
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/canary version")
  end
end
EOF

if command -v ruby >/dev/null 2>&1; then
  ruby -c "$formula" >/dev/null
fi

if [ "$dry_run" -eq 1 ]; then
  cat "$formula"
  exit 0
fi

tap_dir="$tmpdir/tap"
gh repo clone "$tap_repo" "$tap_dir" -- --depth 1 >/dev/null
mkdir -p "$tap_dir/Formula"

if [ -f "$tap_dir/Formula/canary.rb" ] && cmp -s "$formula" "$tap_dir/Formula/canary.rb"; then
  echo "update-homebrew-tap: $tap_repo Formula/canary.rb is already at $tag"
  exit 0
fi

cp "$formula" "$tap_dir/Formula/canary.rb"
git -C "$tap_dir" add Formula/canary.rb
git -C "$tap_dir" commit -m "Bump canary to ${tag}" >/dev/null
git -C "$tap_dir" push origin HEAD:main >/dev/null
echo "update-homebrew-tap: updated $tap_repo Formula/canary.rb to $tag"
