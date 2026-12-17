#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
retry="$repo_root/scripts/retry-transport.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/canary-retry-transport-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM

# A stand-in command: it fails with the given message until its counter file
# reaches the given call, then prints a result and succeeds.
cat >"$work/flaky" <<'SH'
#!/usr/bin/env bash
count_file="$1" succeed_on="$2" message="$3" status="${4:-1}"
count=$(($(cat "$count_file" 2>/dev/null || echo 0) + 1))
echo "$count" >"$count_file"
if [ "$count" -ge "$succeed_on" ]; then
	echo "result"
	exit 0
fi
echo "$message" >&2
exit "$status"
SH
chmod +x "$work/flaky"

fail() {
	echo "retry-transport_test: $1" >&2
	exit 1
}

calls() { cat "$work/$1.count"; }

run() {
	local name="$1"
	shift
	set +e
	RETRY_TRANSPORT_DELAYS="0 0" "$retry" "$work/flaky" "$work/$name.count" "$@" >"$work/$name.out" 2>"$work/$name.err"
	run_status=$?
	set -e
}

# The failure that prompted this: one handshake timeout, then a pass.
run timeout 2 'Error: validation failed: error sending request: Post "https://registry.example/v0/validate": net/http: TLS handshake timeout'
[ "$run_status" -eq 0 ] || fail "a handshake timeout followed by a pass must pass"
[ "$(calls timeout)" -eq 2 ] || fail "a handshake timeout must be tried again exactly once"
[ "$(cat "$work/timeout.out")" = "result" ] || fail "the passing attempt's output must reach stdout once"

# The command's own verdict is final.
run verdict 2 'Error: validation failed: server.json: version is required'
[ "$run_status" -eq 1 ] || fail "a refused document must fail"
[ "$(calls verdict)" -eq 1 ] || fail "a refused document must not be tried again"
grep -q 'version is required' "$work/verdict.err" || fail "the verdict must reach stderr"

run checksum 2 'sha256sum: WARNING: 1 computed checksum did NOT match' 3
[ "$run_status" -eq 3 ] || fail "the command's exit status must be returned"
[ "$(calls checksum)" -eq 1 ] || fail "a checksum mismatch must not be tried again"

# A server that never answers fails after the last attempt, with its status.
run down 99 'HTTP 503: Service Unavailable' 7
[ "$run_status" -eq 7 ] || fail "an unreachable server must fail with the command's status"
[ "$(calls down)" -eq 3 ] || fail "two pauses mean three attempts"

set +e
"$retry" >/dev/null 2>&1
usage_status=$?
RETRY_TRANSPORT_DELAYS="soon" "$retry" true >/dev/null 2>&1
delay_status=$?
set -e
[ "$usage_status" -eq 2 ] || fail "no command is a usage error"
[ "$delay_status" -eq 2 ] || fail "a pause that is not whole seconds is a usage error"

echo "retry-transport: OK"
