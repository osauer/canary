#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The listing image without a container runtime: build the binary the root
# Dockerfile builds, the same way, and prove that `canary mcp` answers MCP
# `initialize` and `tools/list` over stdio with no daemon, no account and no
# configuration of the machine it runs on. A server that does not answer
# fails the probe. scripts/listing-image.sh proves the image itself where a
# container runtime exists.
#
#   scripts/listing-binary_test.sh
#
# Isolation, because this may run on the operator machine beside the live
# daemon and broker gateway: the server starts with an empty environment, a
# HOME, XDG directories and a socket path of its own under a temporary
# directory, and a config that pins the broker gateway to port 1 on
# loopback, so nothing it might start can reach a live daemon or gateway.
# The two requests never dial; the test fails if the server left a file, a
# socket or a process behind.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
probe="$repo_root/scripts/mcp-stdio-probe.sh"
dockerfile="$repo_root/Dockerfile"
work="$(mktemp -d "${TMPDIR:-/tmp}/canary-listing-binary.XXXXXX")"
work="$(cd "$work" && pwd -P)"

# leftovers lists the processes whose command line names this test's
# directory: only those are ever signalled.
leftovers() {
	pgrep -f -- "$work" 2>/dev/null || true
}
cleanup() {
	local pid
	for pid in $(leftovers); do
		kill "$pid" 2>/dev/null || true
	done
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "listing-binary test: $*" >&2
	exit 1
}

# The Dockerfile's Go toolchain is the one go.mod names, it builds
# ./cmd/canary without build tags, and the image runs `canary mcp`.
[ -f "$dockerfile" ] || fail "no Dockerfile at the repository root"
want_go="$(awk '$1 == "go" { print $2; exit }' "$repo_root/go.mod")"
have_go="$(sed -n 's/^FROM golang:\([^ ]*\) .*/\1/p' "$dockerfile" | sed -n 1p)"
[ -n "$want_go" ] || fail "go.mod names no go version"
[ "$have_go" = "$want_go" ] || fail "the Dockerfile builds with golang:${have_go:-?}, go.mod says go $want_go"
build_line="$(grep -E '^RUN .*go build' "$dockerfile" || true)"
case "$build_line" in
*"CGO_ENABLED=0"*"./cmd/canary"*) ;;
*) fail "the Dockerfile does not build ./cmd/canary with CGO_ENABLED=0: ${build_line:-no go build line}" ;;
esac
case "$build_line" in
*"-tags"*) fail "the Dockerfile builds with tags; the listing image is the default build: $build_line" ;;
esac
grep -qE '^ENTRYPOINT \[[^]]*"mcp"\]' "$dockerfile" || fail "the Dockerfile's ENTRYPOINT does not run mcp"

# The binary, built as the Dockerfile builds it, and once for linux, which
# compiles the linux-only files the image builds and this machine may not.
build() {
	(cd "$repo_root" && CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' "$@" ./cmd/canary)
}
build -o "$work/canary"
GOOS=linux GOARCH=amd64 build -o "$work/canary-linux"
rm -f "$work/canary-linux"

mkdir -p "$work/home" "$work/config/ibkr" "$work/state" "$work/cache" "$work/run"
chmod 700 "$work/run"
printf '[gateway]\nhost = "127.0.0.1"\nport = 1\n' >"$work/config/ibkr/config.toml"
isolated=(env -i PATH=/usr/bin:/bin
	HOME="$work/home"
	XDG_CONFIG_HOME="$work/config"
	XDG_STATE_HOME="$work/state"
	XDG_CACHE_HOME="$work/cache"
	XDG_RUNTIME_DIR="$work/run"
	CANARY_SOCKET="$work/run/none.sock")
snapshot() {
	(cd "$work" && find home config state cache run -print | LC_ALL=C sort)
}
before="$(snapshot)"

out="$(MCP_PROBE_TIMEOUT=60 "$probe" "${isolated[@]}" "$work/canary" mcp 2>&1)" ||
	fail "canary mcp did not answer with no daemon: $out"
case "$out" in
"mcp probe: canary answered initialize and listed "*" tools") ;;
*) fail "probe said: $out" ;;
esac
echo "$out"

after="$(snapshot)"
[ "$before" = "$after" ] || fail "canary mcp wrote to its isolated home: $(diff <(printf '%s\n' "$before") <(printf '%s\n' "$after") || true)"
[ -z "$(leftovers)" ] || fail "canary mcp left a process behind: $(pgrep -fl -- "$work" || true)"

# A server that does not answer fails, under the same isolation: one that
# exits at once, and the same binary run as a command that is not a server.
if out="$(MCP_PROBE_TIMEOUT=10 "$probe" "${isolated[@]}" false 2>&1)"; then
	fail "the probe passed a server that exits without answering: $out"
fi
if out="$(MCP_PROBE_TIMEOUT=10 "$probe" "${isolated[@]}" "$work/canary" version 2>&1)"; then
	fail "the probe passed canary version: $out"
fi
grep -qF "no initialize result" <<<"$out" || fail "probe said: $out"
