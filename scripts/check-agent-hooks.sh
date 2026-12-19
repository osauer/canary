#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Every hook script that .claude/settings.json and .codex/hooks.json run
# exists, is tracked as executable, and is executable here; so is every
# repository script a hook hands over to with "$repo_root/<path>". A hook
# path that a move leaves behind switches the broker guard off without an
# error, since a missing hook script does not block the tool call.

set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

fail=0
checked=0

# check_script path source: the script is tracked as 100755 and executable.
check_script() {
	local path="$1" source="$2" mode
	checked=$((checked + 1))
	mode="$(git ls-files -s -- "$path" | awk '{ print $1 }')"
	if [ -z "$mode" ] || [ ! -f "$path" ]; then
		echo "agent hooks: $source runs $path, which is not a tracked file" >&2
		fail=1
		return 1
	fi
	if [ "$mode" != 100755 ] || [ ! -x "$path" ]; then
		echo "agent hooks: $source runs $path, which is not executable (index mode $mode)" >&2
		fail=1
	fi
}

# repo_paths prints the repository paths a hook command or script names
# through the repository root: $CLAUDE_PROJECT_DIR, $(git rev-parse
# --show-toplevel) or a $repo_root variable.
repo_paths() {
	{ grep -oE '(\$\{?(CLAUDE_PROJECT_DIR|repo_root)\}?|\$\(git rev-parse --show-toplevel\))/[A-Za-z0-9_./-]+' || true; } |
		sed -E 's#^(\$\{?(CLAUDE_PROJECT_DIR|repo_root)\}?|\$\(git rev-parse --show-toplevel\))/##' | sort -u
}

for config in .claude/settings.json .codex/hooks.json; do
	if [ ! -f "$config" ]; then
		echo "agent hooks: $config is missing" >&2
		fail=1
		continue
	fi
	commands="$(jq -r '.. | objects | select(has("command")) | .command' "$config")"
	paths="$(printf '%s\n' "$commands" | repo_paths)"
	if [ -z "$paths" ]; then
		echo "agent hooks: $config runs no repository script" >&2
		fail=1
		continue
	fi
	while IFS= read -r path; do
		check_script "$path" "$config" || continue
		while IFS= read -r next; do
			[ -n "$next" ] || continue
			check_script "$next" "$path" || true
		done < <(repo_paths <"$path")
	done <<<"$paths"
done

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo "agent hooks: all $checked hook script references exist and are executable"
