#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Run an MCP server command over stdio and check that it answers
# `initialize` with its server info and `tools/list` with at least one tool.
#
#   scripts/mcp-stdio-probe.sh <command> [args...]
#
# MCP_PROBE_TIMEOUT bounds the whole exchange in seconds (default 60).
# Prints the server name and tool count; exits 1 when either answer is
# missing or malformed.

set -euo pipefail

if [ "$#" -eq 0 ]; then
	echo "usage: scripts/mcp-stdio-probe.sh <command> [args...]" >&2
	exit 2
fi
timeout="${MCP_PROBE_TIMEOUT:-60}"

work="$(mktemp -d "${TMPDIR:-/tmp}/canary-mcp-probe.XXXXXX")"
server_pid=""
cleanup() {
	exec 3>&- 2>/dev/null || true
	[ -z "$server_pid" ] || kill "$server_pid" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

mkfifo "$work/in"
"$@" <"$work/in" >"$work/out" 2>"$work/err" &
server_pid=$!
# Hold stdin open until both answers arrive: a server may stop at end of
# input before it answers the last request.
exec 3>"$work/in"
# A server that has already exited takes no requests. That is not this
# script's failure: the checks below report the missing answers and show
# the server's stderr.
(
	exec >&3 2>/dev/null
	printf '%s\n' \
		'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"canary-mcp-probe","version":"0"}}}' \
		'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
		'{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
) || true

# answer prints the first response with the given id. A line that is not
# JSON is skipped, so a stray log line cannot hide an answer.
answer() {
	jq -cR --argjson id "$1" 'fromjson? | select(type == "object" and .id == $id)' "$work/out" 2>/dev/null | sed -n 1p || true
}

deadline=$((SECONDS + timeout))
while [ "$SECONDS" -lt "$deadline" ]; do
	if [ -n "$(answer 2)" ] || ! kill -0 "$server_pid" 2>/dev/null; then
		break
	fi
	sleep 0.2
done
exec 3>&-

init="$(answer 1)"
tools="$(answer 2)"
fail=0
if ! jq -e '.result.serverInfo.name | type == "string" and length > 0' <<<"${init:-null}" >/dev/null; then
	echo "mcp probe: no initialize result with serverInfo.name; got: ${init:-nothing}" >&2
	fail=1
fi
if ! jq -e '.result.tools | type == "array" and length > 0' <<<"${tools:-null}" >/dev/null; then
	echo "mcp probe: no tools/list result with at least one tool; got: $(printf '%.300s' "${tools:-nothing}")" >&2
	fail=1
fi
if [ "$fail" -ne 0 ]; then
	if [ -s "$work/err" ]; then
		echo "mcp probe: server stderr:" >&2
		tail -n 20 "$work/err" >&2
	fi
	exit 1
fi
echo "mcp probe: $(jq -r '.result.serverInfo.name' <<<"$init") answered initialize and listed $(jq '.result.tools | length' <<<"$tools") tools"
