#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# update-homebrew-tap.sh — regenerate Formula/canary.rb in osauer/homebrew-tap
# from a published Canary release's SHA256SUMS (standard binary only, never
# canary-trading).
#
# Usage:
#   ./scripts/update-homebrew-tap.sh [--dry-run] [--skip-if-older] [--tap-repo OWNER/REPO] [--tap-remote URL] [--sums-file PATH] vX.Y.Z
set -eu

usage() {
  echo "usage: $0 [--dry-run] [--skip-if-older] [--tap-repo osauer/homebrew-tap] [--tap-remote URL] [--sums-file path/to/SHA256SUMS] vX.Y.Z" >&2
}

dry_run=0
skip_if_older=0
tap_repo="osauer/homebrew-tap"
tap_remote=""
source_repo="osauer/canary"
sums_file=""
tag=""

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run)
      dry_run=1
      shift
      ;;
    --skip-if-older)
      skip_if_older=1
      shift
      ;;
    --tap-repo)
      [ $# -ge 2 ] || { usage; exit 1; }
      tap_repo=$2
      shift 2
      ;;
    --tap-remote)
      [ $# -ge 2 ] || { usage; exit 1; }
      tap_remote=$2
      shift 2
      ;;
    --sums-file)
      [ $# -ge 2 ] || { usage; exit 1; }
      sums_file=$2
      shift 2
      ;;
    --*)
      echo "update-homebrew-tap: unknown option '$1'" >&2
      usage
      exit 1
      ;;
    *)
      if [ -n "$tag" ]; then
        echo "update-homebrew-tap: unexpected extra argument '$1'" >&2
        usage
        exit 1
      fi
      tag=$1
      shift
      ;;
  esac
done

[ -n "$tag" ] || {
  usage
  exit 1
}

# Stable vX.Y.Z only. In release pipeline mode (--skip-if-older), prereleases
# skip cleanly rather than failing the release or entering Homebrew stable.
if printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+-[A-Za-z0-9.-]+$'; then
  if [ "$skip_if_older" -eq 1 ]; then
    echo "update-homebrew-tap: skipping prerelease $tag"
    exit 0
  fi
  echo "update-homebrew-tap: stable release tag vX.Y.Z required (got '$tag')" >&2
  exit 1
fi
if ! printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo "update-homebrew-tap: stable release tag vX.Y.Z required (got '$tag')" >&2
  exit 1
fi
version=${tag#v}

# Compare two plain X.Y.Z semver strings: prints -1, 0, or 1.
compare_semver() {
  awk -v a="$1" -v b="$2" 'BEGIN {
    split(a, av, "."); split(b, bv, ".");
    for (i = 1; i <= 3; i++) {
      if ((av[i] + 0) < (bv[i] + 0)) { print -1; exit }
      if ((av[i] + 0) > (bv[i] + 0)) { print 1; exit }
    }
    print 0
  }'
}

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
if [ -n "$tap_remote" ]; then
  git clone --depth 1 --quiet "$tap_remote" "$tap_dir"
else
  gh repo clone "$tap_repo" "$tap_dir" -- --depth 1 >/dev/null
fi
mkdir -p "$tap_dir/Formula"

if [ -f "$tap_dir/Formula/canary.rb" ]; then
  current_version=$(sed -n 's/^[[:space:]]*version "\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)"[[:space:]]*$/\1/p' "$tap_dir/Formula/canary.rb" | head -n 1)
  if [ -n "$current_version" ]; then
    cmp_result=$(compare_semver "$version" "$current_version")
    if [ "$cmp_result" -lt 0 ]; then
      if [ "$skip_if_older" -eq 1 ]; then
        echo "update-homebrew-tap: $tap_repo Formula/canary.rb is already at newer v${current_version}; skipping ${tag}"
        exit 0
      fi
      echo "update-homebrew-tap: refusing to downgrade $tap_repo Formula/canary.rb from v${current_version} to ${tag}" >&2
      exit 1
    fi
  fi
  if cmp -s "$formula" "$tap_dir/Formula/canary.rb"; then
    echo "update-homebrew-tap: $tap_repo Formula/canary.rb is already at $tag"
    exit 0
  fi
fi

cp "$formula" "$tap_dir/Formula/canary.rb"
git -C "$tap_dir" add Formula/canary.rb
git -C "$tap_dir" commit -m "Bump canary to ${tag}" >/dev/null
git -C "$tap_dir" push origin HEAD:main >/dev/null
echo "update-homebrew-tap: updated $tap_repo Formula/canary.rb to $tag"
