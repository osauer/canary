#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# publish-npm-mcp.sh — verify and publish @osauer/canary-mcp from a Canary
# release's Ed25519-signed SHA256SUMS (standard binary launcher only, never
# canary-trading). Idempotent when the target version is already published.
#
# Usage:
#   ./scripts/publish-npm-mcp.sh [--dry-run] [--oidc] [--skip-if-published] [--package-dir DIR] [--registry-url URL] [--sums-file PATH] [--sig-file PATH] [--public-key PATH] vX.Y.Z
set -eu

usage() {
  echo "usage: $0 [--dry-run] [--oidc] [--skip-if-published] [--package-dir DIR] [--registry-url URL] [--sums-file PATH] [--sig-file PATH] [--public-key PATH] vX.Y.Z" >&2
}

script_dir=$(cd "$(dirname "$0")" && pwd)
repo_root=$(cd "$script_dir/.." && pwd)

dry_run=0
oidc=0
skip_if_published=0
package_dir="$repo_root/packaging/npm/canary-mcp"
registry_url="https://registry.npmjs.org"
source_repo="osauer/canary"
sums_file=""
sig_file=""
public_key="$repo_root/internal/update/release-signing-key.ed25519.pem"
tag=""

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run)
      dry_run=1
      shift
      ;;
    --oidc)
      oidc=1
      shift
      ;;
    --skip-if-published)
      skip_if_published=1
      shift
      ;;
    --package-dir)
      [ $# -ge 2 ] || { usage; exit 1; }
      package_dir=$2
      shift 2
      ;;
    --registry-url)
      [ $# -ge 2 ] || { usage; exit 1; }
      registry_url=${2%/}
      shift 2
      ;;
    --sums-file)
      [ $# -ge 2 ] || { usage; exit 1; }
      sums_file=$2
      shift 2
      ;;
    --sig-file)
      [ $# -ge 2 ] || { usage; exit 1; }
      sig_file=$2
      shift 2
      ;;
    --public-key)
      [ $# -ge 2 ] || { usage; exit 1; }
      public_key=$2
      shift 2
      ;;
    --*)
      echo "publish-npm-mcp: unknown option '$1'" >&2
      usage
      exit 1
      ;;
    *)
      if [ -n "$tag" ]; then
        echo "publish-npm-mcp: unexpected extra argument '$1'" >&2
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

if printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+-[A-Za-z0-9.-]+$'; then
  if [ "$skip_if_published" -eq 1 ]; then
    echo "publish-npm-mcp: skipping prerelease $tag"
    exit 0
  fi
  echo "publish-npm-mcp: stable release tag vX.Y.Z required (got '$tag')" >&2
  exit 1
fi
if ! printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo "publish-npm-mcp: stable release tag vX.Y.Z required (got '$tag')" >&2
  exit 1
fi
version=${tag#v}

command -v node >/dev/null 2>&1 || {
  echo "publish-npm-mcp: node is required" >&2
  exit 1
}
command -v npm >/dev/null 2>&1 || {
  echo "publish-npm-mcp: npm is required" >&2
  exit 1
}
[ -f "$package_dir/package.json" ] || {
  echo "publish-npm-mcp: missing $package_dir/package.json" >&2
  exit 1
}
[ -r "$public_key" ] || {
  echo "publish-npm-mcp: cannot read Ed25519 public key '$public_key'" >&2
  exit 1
}

# Validate package.json name, pinned version, and zero dependencies.
node --input-type=module - "$package_dir/package.json" "$version" <<'NODE'
import fs from 'node:fs';
const [pkgPath, wantVersion] = process.argv.slice(2);
const pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
if (pkg.name !== '@osauer/canary-mcp') {
  console.error(`publish-npm-mcp: expected package name "@osauer/canary-mcp", got "${pkg.name}"`);
  process.exit(1);
}
if (pkg.version !== wantVersion) {
  console.error(`publish-npm-mcp: package.json version "${pkg.version}" != release version "${wantVersion}"`);
  process.exit(1);
}
const deps = Object.keys(pkg.dependencies || {});
if (deps.length !== 0) {
  console.error(`publish-npm-mcp: package must have zero runtime dependencies (found: ${deps.join(', ')})`);
  process.exit(1);
}
NODE

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/canary-publish-npm-mcp.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

if [ -n "$sums_file" ] || [ -n "$sig_file" ]; then
  [ -r "$sums_file" ] && [ -r "$sig_file" ] || {
    echo "publish-npm-mcp: both --sums-file and --sig-file must be readable when overriding release downloads" >&2
    exit 1
  }
  cp "$sums_file" "$tmpdir/SHA256SUMS"
  cp "$sig_file" "$tmpdir/SHA256SUMS.ed25519"
else
  command -v gh >/dev/null 2>&1 || {
    echo "publish-npm-mcp: gh CLI is required to download release checksums" >&2
    exit 1
  }
  gh release download "$tag" \
    --repo "$source_repo" \
    --pattern 'SHA256SUMS' \
    --pattern 'SHA256SUMS.ed25519' \
    --dir "$tmpdir" >/dev/null
fi

# Verify Ed25519 signature over SHA256SUMS and confirm all 4 standard tarballs exist.
node --input-type=module - "$package_dir" "$tmpdir/SHA256SUMS" "$tmpdir/SHA256SUMS.ed25519" "$public_key" "$tag" <<'NODE'
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const [pkgDir, sumsPath, sigPath, keyPath, tag] = process.argv.slice(2);
const verifyUrl = pathToFileURL(path.join(pkgDir, 'lib', 'verify.js')).href;
const { verifyEd25519Signature, parseChecksumForAsset } = await import(verifyUrl);

const sumsBytes = fs.readFileSync(sumsPath);
const sigBytes = fs.readFileSync(sigPath);
const keyPem = fs.readFileSync(keyPath, 'utf8');

verifyEd25519Signature(sumsBytes, sigBytes, keyPem);
for (const target of ['darwin-arm64', 'darwin-amd64', 'linux-amd64', 'linux-arm64']) {
  parseChecksumForAsset(sumsBytes, `canary-${tag}-${target}.tar.gz`);
}
NODE

# Always run the package's own node --test suite before packing or publishing.
(cd "$package_dir" && node --test test/*.test.js) >/dev/null

# Idempotency check: if this exact version is already on the registry, succeed cleanly.
if command -v curl >/dev/null 2>&1; then
  status=$(curl -sS -o /dev/null -w '%{http_code}' "${registry_url}/@osauer%2Fcanary-mcp/${version}" || printf '000')
  case "$status" in
    200)
      echo "publish-npm-mcp: @osauer/canary-mcp@${version} is already published on ${registry_url}"
      exit 0
      ;;
    404)
      ;;
    *)
      if [ "$dry_run" -eq 0 ] || [ "$skip_if_published" -eq 1 ]; then
        echo "publish-npm-mcp: failed to query ${registry_url} (HTTP ${status})" >&2
        exit 1
      fi
      ;;
  esac
fi

# npm points the `latest` dist-tag at whatever it publishes unless told
# otherwise, and `npx @osauer/canary-mcp` follows `latest`. A version below the
# registry's current latest (a fix on an older major line, or an older patch)
# is published under latest-v<major> instead. npm refuses a dist-tag that
# parses as a semver range, which `v3` does and `latest-v3` does not. When the
# registry cannot be read, nothing is published: a guessed tag could move
# every npx user to an older line.
dist_tag=""
command -v curl >/dev/null 2>&1 || {
  echo "publish-npm-mcp: curl is required to read the registry's dist-tags" >&2
  exit 1
}
packument="$tmpdir/packument.json"
dist_status=$(curl -sS -o "$packument" -w '%{http_code}' \
  -H 'Accept: application/vnd.npm.install-v1+json' \
  "${registry_url}/@osauer%2Fcanary-mcp" || printf '000')
case "$dist_status" in
  200)
    dist_tag=$(node - "$packument" "$version" <<'NODE'
const fs = require('fs');
const [packumentPath, version] = process.argv.slice(2);
const parse = (v) => {
  const m = /^(\d+)\.(\d+)\.(\d+)$/.exec(String(v));
  return m ? m.slice(1).map(Number) : null;
};
let latest;
try {
  latest = JSON.parse(fs.readFileSync(packumentPath, 'utf8'))['dist-tags'].latest;
} catch (error) {
  console.error(`publish-npm-mcp: registry dist-tags are unreadable: ${error.message}`);
  process.exit(1);
}
const have = parse(latest);
const want = parse(version);
if (!have || !want) {
  console.error(`publish-npm-mcp: cannot compare ${version} with the registry's latest "${latest}"`);
  process.exit(1);
}
const order = want.findIndex((part, i) => part !== have[i]);
const older = order !== -1 && want[order] < have[order];
console.log(older ? `latest-v${want[0]}` : 'latest');
NODE
    ) || exit 1
    ;;
  404)
    dist_tag=latest
    ;;
  *)
    if [ "$dry_run" -eq 0 ]; then
      echo "publish-npm-mcp: failed to read dist-tags from ${registry_url} (HTTP ${dist_status}); refusing to publish without knowing latest" >&2
      exit 1
    fi
    ;;
esac
echo "publish-npm-mcp: @osauer/canary-mcp@${version} takes dist-tag ${dist_tag:-<undecided: registry unreadable>}"

if [ "$dry_run" -eq 1 ]; then
  (cd "$package_dir" && npm pack --dry-run)
  echo "publish-npm-mcp: dry-run OK for @osauer/canary-mcp@${version}"
  exit 0
fi

if [ "$oidc" -eq 1 ]; then
  npm_ver=$(npm --version 2>/dev/null || printf '0.0.0')
  semver_ok=$(awk -v cur="$npm_ver" 'BEGIN {
    sub(/-.*/, "", cur);
    n = split(cur, v, ".");
    if (n < 3) { print 0; exit }
    maj = v[1] + 0; min = v[2] + 0; pat = v[3] + 0;
    if (maj > 11 || (maj == 11 && min > 5) || (maj == 11 && min == 5 && pat >= 1)) print 1;
    else print 0;
  }')
  if [ "$semver_ok" -ne 1 ]; then
    echo "publish-npm-mcp: --oidc requires npm >= 11.5.1 for Trusted Publishing (got ${npm_ver})" >&2
    exit 1
  fi
  (cd "$package_dir" && npm publish --provenance --access public --tag "$dist_tag" --registry "$registry_url")
  echo "publish-npm-mcp: published @osauer/canary-mcp@${version} (dist-tag ${dist_tag}) via OIDC to ${registry_url}"
  exit 0
fi

if ! npm whoami --registry "$registry_url" >/dev/null 2>&1; then
  echo "publish-npm-mcp: npm authentication required; run 'npm login' then publish:" >&2
  echo "  (cd packaging/npm/canary-mcp && npm publish --access public --tag ${dist_tag})" >&2
  exit 1
fi

(cd "$package_dir" && npm publish --access public --tag "$dist_tag" --registry "$registry_url")
echo "publish-npm-mcp: published @osauer/canary-mcp@${version} (dist-tag ${dist_tag}) to ${registry_url}"
