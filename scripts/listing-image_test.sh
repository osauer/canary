#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for listing-image.sh and mcp-stdio-probe.sh, with no Docker
# needed: the probe passes a server that answers both requests and fails one
# that lists no tools or exits; the listing test fails without a committed
# Dockerfile, reports "not run" without an engine, and with a stand-in
# docker runs the image with no network and no credentials.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
probe="$repo_root/scripts/mcp-stdio-probe.sh"
listing="$repo_root/scripts/listing-image.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-listing-image-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "listing-image test: $*" >&2
	exit 1
}

# A stdio server that answers initialize and tools/list; TOOLS sets the
# tool list it returns.
cat >"$test_root/server.sh" <<'SERVER'
#!/usr/bin/env bash
tools='[{"name":"status"}]'
[ -z "${TOOLS:-}" ] || tools="$TOOLS"
echo "a log line on stdout"
while IFS= read -r line; do
	id="$(jq -r '.id // empty' <<<"$line")"
	case "$(jq -r .method <<<"$line")" in
	initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"stub","version":"0"}}}\n' "$id" ;;
	tools/list) printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":%s}}\n' "$id" "$tools" ;;
	esac
done
SERVER
chmod +x "$test_root/server.sh"

out="$("$probe" "$test_root/server.sh" 2>&1)" || fail "probe failed a conforming server: $out"
grep -qF "stub answered initialize and listed 1 tools" <<<"$out" || fail "probe said: $out"
if out="$(TOOLS='[]' "$probe" "$test_root/server.sh" 2>&1)"; then
	fail "probe passed a server with no tools: $out"
fi
grep -qF "no tools/list result with at least one tool" <<<"$out" || fail "probe said: $out"
if out="$(MCP_PROBE_TIMEOUT=5 "$probe" sh -c 'echo starting >&2; exit 3' 2>&1)"; then
	fail "probe passed a server that exited: $out"
fi
grep -qF "no initialize result" <<<"$out" || fail "probe said: $out"
grep -qF "starting" <<<"$out" || fail "probe hid the server's stderr: $out"

# The same when the server is gone before the probe writes its requests,
# whether or not the caller ignores SIGPIPE (hosted runners do): a copy of
# the probe that waits before writing still reports the missing answer.
awk '{ print } /^exec 3>"\$work\/in"$/ { print "sleep 1" }' "$probe" >"$test_root/late-probe.sh"
[ "$(grep -c '^sleep 1$' "$test_root/late-probe.sh")" -eq 1 ] || fail "could not delay the probe's write"
for sigpipe in default ignored; do
	if out="$(
		[ "$sigpipe" = default ] || trap '' PIPE
		MCP_PROBE_TIMEOUT=5 bash "$test_root/late-probe.sh" sh -c 'echo starting >&2; exit 3' 2>&1
	)"; then
		fail "probe passed a server that exited before the requests (SIGPIPE $sigpipe): $out"
	fi
	grep -qF "no initialize result" <<<"$out" || fail "probe lost its diagnosis (SIGPIPE $sigpipe): $out"
	grep -qF "starting" <<<"$out" || fail "probe hid the server's stderr (SIGPIPE $sigpipe): $out"
	! grep -qF "jsonrpc" <<<"$out" || fail "probe printed its own requests (SIGPIPE $sigpipe): $out"
done

# A stand-in docker: `info` fails unless DOCKER_UP is set, `build` reads its
# context, `run` records its arguments and starts the stub server.
mkdir -p "$test_root/bin"
cat >"$test_root/bin/docker" <<DOCKER
#!/usr/bin/env bash
case "\$1" in
info) [ -n "\${DOCKER_UP:-}" ] ;;
build) cat >/dev/null ;;
run) printf '%s\n' "\$*" >"$test_root/run-args"; exec "$test_root/server.sh" ;;
image) exit 0 ;;
esac
DOCKER
chmod +x "$test_root/bin/docker"

repo="$test_root/repo"
mkdir -p "$repo"
git -C "$repo" init -q
printf 'readme\n' >"$repo/README.md"
git -C "$repo" add README.md
git -C "$repo" -c user.name=t -c user.email=t@example.test commit -q -m readme

set +e
out="$(cd "$repo" && PATH="$test_root/bin:$PATH" "$listing" 2>&1)"
status=$?
set -e
[ "$status" -eq 1 ] || fail "no Dockerfile: exit $status, want 1: $out"
grep -qF "HEAD has no Dockerfile" <<<"$out" || fail "no Dockerfile: $out"

# An uncommitted Dockerfile does not count; a committed one does.
printf 'FROM scratch\n' >"$repo/Dockerfile"
out="$(cd "$repo" && PATH="$test_root/bin:$PATH" "$listing" 2>&1)" && fail "an uncommitted Dockerfile passed: $out"
git -C "$repo" add Dockerfile
git -C "$repo" -c user.name=t -c user.email=t@example.test commit -q -m dockerfile

set +e
out="$(cd "$repo" && PATH="$test_root/bin:$PATH" "$listing" 2>&1)"
status=$?
set -e
[ "$status" -eq 2 ] || fail "no engine: exit $status, want 2: $out"
grep -qF "NOT RUN" <<<"$out" || fail "no engine: $out"
grep -qF "proof pending: first build with a container runtime" <<<"$out" || fail "no engine: $out"

# No docker command at all: a PATH with only what the script needs before it
# looks for one.
mkdir -p "$test_root/no-docker"
for tool in bash git dirname; do
	ln -s "$(command -v "$tool")" "$test_root/no-docker/$tool"
done
set +e
out="$(cd "$repo" && PATH="$test_root/no-docker" "$listing" 2>&1)"
status=$?
set -e
[ "$status" -eq 2 ] || fail "no docker command: exit $status, want 2: $out"
grep -qF "NOT RUN: no docker command" <<<"$out" || fail "no docker command: $out"
grep -qF "proof pending: first build with a container runtime" <<<"$out" || fail "no docker command: $out"

out="$(cd "$repo" && DOCKER_UP=1 PATH="$test_root/bin:$PATH" "$listing" 2>&1)" || fail "stand-in engine: $out"
grep -qF "answered with no network and no credentials" <<<"$out" || fail "stand-in engine: $out"
args="$(cat "$test_root/run-args")"
case "$args" in
*"--network none"*) ;;
*) fail "the image ran with network access: docker $args" ;;
esac
case "$args" in
*" -e "* | *"--env"* | *" -v "* | *"--volume"* | *"--mount"*) fail "the image ran with environment or mounts: docker $args" ;;
esac
