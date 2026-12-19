#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for check-agent-hooks.sh: the hook paths of both agent
# configurations pass while they exist, and fail when a hook script moves,
# loses its executable mode, or when the script a wrapper hands over to
# moves (the second hop a move would break silently).

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-agent-hooks.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-agent-hooks-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "check-agent-hooks test: $*" >&2
	exit 1
}

write() {
	mkdir -p "$(dirname "$test_root/$1")"
	printf '%s\n' "$2" >"$test_root/$1"
}

expect_fail() {
	local out
	if out="$(cd "$test_root" && "$checker" 2>&1)"; then
		fail "passed, want a failure naming '$1':"$'\n'"$out"
	fi
	grep -qF -- "$1" <<<"$out" || fail "failed without naming '$1':"$'\n'"$out"
}

expect_pass() {
	local out
	out="$(cd "$test_root" && "$checker" 2>&1)" || fail "failed on a conforming tree:"$'\n'"$out"
	grep -qF -- "$1" <<<"$out" || fail "passed without saying '$1':"$'\n'"$out"
}

write .claude/settings.json '{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"bash \"$CLAUDE_PROJECT_DIR/hooks/guard.sh\""}]}]}}'
write .codex/hooks.json '{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"/usr/bin/env bash \"$(git rev-parse --show-toplevel)/.codex/hooks/guard.sh\""}]}]}}'
write hooks/guard.sh 'exit 0'
write .codex/hooks/guard.sh $'repo_root="$(git rev-parse --show-toplevel)"\nexec /usr/bin/env bash "$repo_root/hooks/guard.sh"'
chmod +x "$test_root/hooks/guard.sh" "$test_root/.codex/hooks/guard.sh"
git -C "$test_root" init -q
git -C "$test_root" add .

expect_pass "all 3 hook script references"

# The Claude hook moves and its configuration still names the old path.
git -C "$test_root" mv hooks claude-plugin-hooks
expect_fail ".claude/settings.json runs hooks/guard.sh, which is not a tracked file"
# The wrapper's target moved with it: the second hop fails too.
expect_fail ".codex/hooks/guard.sh runs hooks/guard.sh, which is not a tracked file"
git -C "$test_root" mv claude-plugin-hooks hooks
expect_pass "all 3 hook script references"

# Executable on disk but not in the index: a fresh clone could not run it.
git -C "$test_root" update-index --chmod=-x hooks/guard.sh
expect_fail "runs hooks/guard.sh, which is not executable (index mode 100644)"
git -C "$test_root" update-index --chmod=+x hooks/guard.sh
expect_pass "all 3 hook script references"

# A configuration that names no repository script at all.
write .codex/hooks.json '{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"true"}]}]}}'
expect_fail ".codex/hooks.json runs no repository script"
