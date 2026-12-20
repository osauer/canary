#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-release-latest.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-release-latest-test.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT HUP INT TERM

fail() {
	echo "check-release-latest test: $*" >&2
	exit 1
}

# A stub gh that answers the release listing from a fixture, one TSV row per
# release as the real --jq filter prints them, or fails like an unreachable
# API. It also proves the listing asks for every page.
fake_bin="$test_root/bin"
mkdir -p "$fake_bin"
cat >"$fake_bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
case " $* " in
*" --paginate "*) ;;
*) echo "stub gh: listing must paginate" >&2; exit 3 ;;
esac
[ -f "$RELEASE_LATEST_FIXTURE" ] || { echo "stub gh: HTTP 502" >&2; exit 1; }
cat "$RELEASE_LATEST_FIXTURE"
GH
chmod 0755 "$fake_bin/gh"
fixture="$test_root/releases.tsv"

releases() {
	printf '%s\n' "$@" | tr ' ' '\t' >"$fixture"
}

expect() {
	local version="$1" want="$2" got
	got="$(PATH="$fake_bin:$PATH" RELEASE_LATEST_FIXTURE="$fixture" "$checker" "$version")" ||
		fail "$version: decision failed, want $want"
	[ "$got" = "$want" ] || fail "$version: got $got, want $want"
}

expect_refused() {
	local label="$1" version="$2"
	if PATH="$fake_bin:$PATH" RELEASE_LATEST_FIXTURE="$fixture" "$checker" "$version" >"$test_root/out" 2>/dev/null; then
		fail "$label: decided $(cat "$test_root/out") instead of refusing"
	fi
	[ ! -s "$test_root/out" ] || fail "$label: printed a decision while refusing"
}

releases \
	'v4.0.0 false false' \
	'v4.1.0-rc.1 false true' \
	'v4.2.0 true false' \
	'v3.57.1 false false' \
	'v2.8.5 false false' \
	'canary--v4.0.0 false false'

# A maintenance release on an older major never takes the mark.
expect v3.57.2 false
expect v2.8.6 false
# The newest line's next patch, minor and major take it; so does a re-run of
# the current latest.
expect v4.0.1 true
expect v4.1.0 true
expect v5.0.0 true
expect v4.0.0 true
# A draft or a prerelease above the target does not count as published.
expect v4.0.10 true

# An older patch on the newest line, published after a newer minor, does not.
releases 'v4.1.0 false false' 'v4.0.1 false false'
expect v4.0.2 false
# Numbers compare as numbers, not text.
releases 'v4.9.0 false false'
expect v4.10.0 true

# A prerelease never takes the mark, whatever the list says.
expect v9.0.0-rc.1 false

# A list that cannot be read, or that holds no stable release, decides nothing.
rm -f "$fixture"
expect_refused "unreadable list" v4.0.1
releases 'v4.1.0-rc.1 false true'
expect_refused "no stable release" v4.0.1
expect_refused "malformed version" v4.0

echo "check-release-latest test: OK"
