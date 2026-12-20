#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Tracked files state rules, not who decided them when: a dated owner or
# operator decision, or a local-time decision stamp, belongs in the commit
# message and Git history, never in a file a release ships. Dates that are
# data (test fixtures, golden files, the stamps the daemon itself writes at
# runtime, which test files assert), release history (CHANGELOG.md, the
# releases page, the approved release-note amendments) and the "Updated:"
# stamp a published page carries are not decisions and pass.
#
#   scripts/check-no-dated-decisions.sh   list offending lines, exit 1
set -eu

cd "$(git rev-parse --show-toplevel)"

date='20[0-9][0-9]-[0-9][0-9]-[0-9][0-9]'
# "owner, 2026-12-15", "Owner decision 2026-10-27", "operator instruction 2026-10-07"
who="(^|[^[:alnum:]_])(owner|operator)('s)?([^[:alnum:]_][^.]{0,60})?$date"
# "2026-12-19 12:51 CET": a decision or incident stamp; data uses UTC.
stamp="$date[ ,]+[0-9]{1,2}:[0-9]{2} ?(CET|CEST)"

# grep_tracked PATTERN-ARGS...: matching tracked lines outside release history
# and fixtures; with TESTS_TOO=0 it also skips test files.
grep_tracked() {
	if [ "${TESTS_TOO:-1}" = 0 ]; then
		set -- "$@" -- . ':!*_test.go' ':!*_test.sh' ':!*.test.mjs' ':!*_test.mjs'
	else
		set -- "$@" -- .
	fi
	git grep -n -I "$@" \
		':!CHANGELOG.md' \
		':!docs/docs/reference/releases.md' \
		':!docs/llms.txt' ':!docs/llms-full.txt' \
		':!.github/release-note-amendments.json' \
		':!**/testdata/**' ':!testdata/**' \
		':!scripts/check-no-dated-decisions.sh' ':!scripts/check-no-dated-decisions_test.sh' || true
}

hits=$(
	{
		grep_tracked -i -E "$who"
		TESTS_TOO=0 grep_tracked -E "$stamp"
	} | sort -u |
		grep -v -E ':[0-9]+:[[:space:]]*(<p>)?(Updated|Written|Revised|更新)(:|：) ?' |
		grep -v -E ':[0-9]+:## v[0-9]+\.[0-9]+\.[0-9]+ — ' || true
)

if [ -n "$hits" ]; then
	printf '%s\n' "$hits" | sed 's/^/dated decision: /' >&2
	echo "state the rule without who decided it when; name the instruction in the commit message" >&2
	exit 1
fi
echo "dated decisions: none in tracked files"
