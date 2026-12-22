#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

#
# build-mcpb.sh - assemble the release MCP Bundle from the native tarballs.
# Called by `make release-mcpb` after `make release-binaries` has produced
# the signed per-platform read-only archives in <dist-dir>.

set -euo pipefail

version="${1:?usage: build-mcpb.sh <version> <dist-dir> <targets>}"
dist_dir="${2:?dist dir required}"
targets="${3:?release targets required}"

case "$version" in
    v[0-9]*.[0-9]*.[0-9]*) ;;
    *)
        echo "build-mcpb: version must look like vX.Y.Z (got $version)" >&2
        exit 2
        ;;
esac

semver="${version#v}"
stage="${dist_dir}/mcpb/canary"
bundle="${dist_dir}/canary-${version}.mcpb"
stable_bundle="${dist_dir}/canary.mcpb"

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
tool_dir="$repo_root/tools/mcpb"
# The script, manifest and lock belong to the release tag checkout. A failed
# install must never fall back to npx, PATH or a controller's installation.
npm --prefix "$tool_dir" ci --include=dev --ignore-scripts --no-audit --no-fund --dry-run=false
mcpb_bin="$tool_dir/node_modules/.bin/mcpb"
if [[ ! -x "$mcpb_bin" ]]; then
    echo "build-mcpb: locked installation did not provide an executable mcpb" >&2
    exit 1
fi
mcpb() {
    "$mcpb_bin" "$@"
}

rm -rf "$stage" "$bundle" "$stable_bundle"
mkdir -p "$stage/server/bin"
install -m 0644 "$repo_root/internal/app/web/icon-512.png" "$stage/icon.png"
install -m 0644 "$repo_root/LICENSE" "$stage/LICENSE"

extract_target_binary() {
    local target="$1" tarball="$2" tmp
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' RETURN
    tar -xzf "$tarball" -C "$tmp" "canary-${version}-${target}/canary"
    install -m 0755 "$tmp/canary-${version}-${target}/canary" "$stage/server/bin/canary-${target}"
}

for target in $targets; do
    tarball="${dist_dir}/canary-${version}-${target}.tar.gz"
    if [[ ! -f "$tarball" ]]; then
        echo "build-mcpb: missing release tarball: $tarball" >&2
        exit 1
    fi
    extract_target_binary "$target" "$tarball"
done

cat > "$stage/server/canary" <<'SH'
#!/usr/bin/env sh
set -eu

server_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *)
        echo "Canary MCPB: unsupported OS $(uname -s); supported: Darwin, Linux" >&2
        exit 127
        ;;
esac

case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *)
        echo "Canary MCPB: unsupported architecture $(uname -m); supported: arm64, amd64" >&2
        exit 127
        ;;
esac

bin="$server_dir/bin/canary-$os-$arch"
if [ ! -x "$bin" ]; then
    echo "Canary MCPB: missing bundled binary $bin" >&2
    exit 127
fi

exec "$bin" "$@"
SH
chmod 0755 "$stage/server/canary"

cat > "$stage/manifest.json" <<JSON
{
  "\$schema": "https://raw.githubusercontent.com/modelcontextprotocol/mcpb/main/schemas/mcpb-manifest-v0.4.schema.json",
  "manifest_version": "0.4",
  "name": "canary",
  "display_name": "Canary",
  "version": "$semver",
  "description": "Canary's local Interactive Brokers MCP server for account, market, reporting and decision review; it can stage an order in TWS for you to send.",
  "long_description": "Canary packages a local Interactive Brokers (IBKR) MCP server for Claude Desktop and other MCPB-compatible clients. It covers health, account, positions, option strategies, named-symbol technical evidence, stock and ETF listing search, live option chains, detailed regime and portfolio stress, broker-reporting status, retrospective Edge review, the daily brief, rulebook, proposals, opportunities, settings, readiness, and order-lifecycle reads. It can stage a limit order for a stock, an ETF or a single option contract in TWS as an untransmitted line that does nothing until you press Transmit there. It exposes no resources, no settings writes and no tool that sends, changes or cancels an order.",
  "icon": "icon.png",
  "icons": [
    {
      "src": "icon.png",
      "size": "512x512"
    }
  ],
  "author": {
    "name": "Oliver Sauer",
    "url": "https://github.com/osauer"
  },
  "repository": {
    "type": "git",
    "url": "https://github.com/osauer/canary"
  },
  "homepage": "https://osauer.dev/canary/",
  "documentation": "https://osauer.dev/canary/docs/",
  "support": "https://github.com/osauer/canary/issues",
  "server": {
    "type": "binary",
    "entry_point": "server/canary",
    "mcp_config": {
      "command": "\${__dirname}/server/canary",
      "args": ["mcp"],
      "env": {}
    }
  },
  "tools_generated": true,
  "keywords": [
    "ibkr",
    "interactive-brokers",
    "mcp",
    "mcpb",
    "tws-api",
    "claude-desktop",
    "finance"
  ],
  "license": "MIT",
  "privacy_policies": [
    "https://github.com/osauer/canary/blob/$version/PRIVACY.md"
  ],
  "compatibility": {
    "platforms": ["darwin", "linux"]
  }
}
JSON

mcpb validate "$stage/manifest.json"
mcpb pack "$stage" "$bundle"
if [[ -n "${MCPB_SIGN_CERT:-}" || -n "${MCPB_SIGN_KEY:-}" ]]; then
    if [[ -z "${MCPB_SIGN_CERT:-}" || -z "${MCPB_SIGN_KEY:-}" ]]; then
        echo "build-mcpb: set both MCPB_SIGN_CERT and MCPB_SIGN_KEY to sign the bundle" >&2
        exit 1
    fi
    sign_args=(sign --cert "$MCPB_SIGN_CERT" --key "$MCPB_SIGN_KEY")
    if [[ -n "${MCPB_SIGN_INTERMEDIATE:-}" ]]; then
        sign_args+=(--intermediate)
        # shellcheck disable=SC2206 # intentional word splitting for multiple intermediate paths
        intermediates=($MCPB_SIGN_INTERMEDIATE)
        sign_args+=("${intermediates[@]}")
    fi
    mcpb "${sign_args[@]}" "$bundle"
    mcpb verify "$bundle"
else
    echo "build-mcpb: bundle is unsigned; set MCPB_SIGN_CERT and MCPB_SIGN_KEY to produce a signed MCPB" >&2
fi
mcpb info "$bundle"
cp "$bundle" "$stable_bundle"
cmp -s "$bundle" "$stable_bundle" || {
    echo "build-mcpb: stable asset differs from versioned bundle: $stable_bundle" >&2
    exit 1
}

unpack_dir="$(mktemp -d)"
trap 'rm -rf "$unpack_dir"' EXIT
mcpb unpack "$bundle" "$unpack_dir" >/dev/null
cmp -s "$repo_root/LICENSE" "$unpack_dir/LICENSE" || {
    echo "build-mcpb: unpacked bundle does not preserve the full repository license" >&2
    exit 1
}
# Read the whole output, then keep line one: `| head -n1` under pipefail fails
# the build with SIGPIPE whenever head exits before `canary version` has
# written its later lines (seen in v3.18.1).
wrapped_out="$("$unpack_dir/server/canary" version)"
wrapped_version="${wrapped_out%%$'\n'*}"
case "$wrapped_version" in
    "canary $version"*|"canary  $version"*|"Canary CLI  $version"*) ;;
    *)
        echo "build-mcpb: unpacked wrapper reports unexpected version: $wrapped_version" >&2
        exit 1
        ;;
esac

echo "build-mcpb: built $bundle"
echo "build-mcpb: copied stable asset $stable_bundle"
echo "build-mcpb: unpacked wrapper verified: $wrapped_version"
