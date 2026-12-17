#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Run one command that makes a single network call, and run it again only when
# it failed without reaching the other side: a handshake or connection timeout,
# a reset, a name that did not resolve, a 429 or a 5xx. Any other failure is
# the command's own verdict and is returned at once, so a refused document or a
# bad checksum is never retried into a pass.
#
# Added 2026-12-17 07:29 CET: the v3.55.1 registry publication failed on one
# TLS handshake timeout from `mcp-publisher validate`, with the release already
# public, and passed unchanged on a manual re-run.
#
# usage: retry-transport.sh <command> [argument...]
# RETRY_TRANSPORT_DELAYS holds the pauses between attempts in seconds; the
# number of attempts is one more than the number of pauses.

set -euo pipefail

if [ "$#" -eq 0 ]; then
	echo "usage: retry-transport.sh <command> [argument...]" >&2
	exit 2
fi

read -r -a delays <<<"${RETRY_TRANSPORT_DELAYS:-5 15 30}"
for delay in "${delays[@]}"; do
	if ! [[ "$delay" =~ ^[0-9]+$ ]]; then
		echo "retry-transport: RETRY_TRANSPORT_DELAYS must be whole seconds" >&2
		exit 2
	fi
done

transport_failure='TLS handshake timeout|error sending request|i/o timeout|[Cc]onnection (reset|refused|timed out)|context deadline exceeded|Client\.Timeout exceeded|no such host|[Tt]emporary failure in name resolution|unexpected EOF|(HTTP|status)( code)?:? (429|5[0-9][0-9])'

work="$(mktemp -d "${TMPDIR:-/tmp}/canary-retry-transport.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM

attempt=0
while :; do
	attempt=$((attempt + 1))
	# To files, then replayed: the calls are short, and a pipe would leave the
	# decision below racing the last line of output.
	set +e
	"$@" >"$work/out" 2>"$work/err"
	status=$?
	set -e
	cat "$work/out"
	cat "$work/err" >&2
	if [ "$status" -eq 0 ]; then
		exit 0
	fi
	if [ "$attempt" -gt "${#delays[@]}" ] || ! grep -Eqh "$transport_failure" "$work/out" "$work/err"; then
		exit "$status"
	fi
	delay="${delays[$((attempt - 1))]}"
	echo "retry-transport: attempt $attempt of $((${#delays[@]} + 1)) did not reach the server; again in ${delay}s" >&2
	sleep "$delay"
done
