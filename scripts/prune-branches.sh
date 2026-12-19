#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Delete the local branches that sessions leave behind once their work has
# landed. A branch goes only when all three hold:
#
#   - its work is on local main: the tip is an ancestor of main, or every
#     commit on it has the same change on main and it holds no merge commit
#     (`git cherry` cannot see inside one);
#   - no worktree has it checked out;
#   - neither its tip nor the branch name was touched within the grace period,
#     so a session that has only just started keeps its branch.
#
# It reads and writes local refs only: no fetch, no remote, no worktree
# removal. Each deletion is appended, with its commit, to
# pruned-branches.log in the shared Git directory;
# `git branch <name> <commit>` restores one. A branch that was an ancestor
# of main restores for good. One whose changes sat on main under other
# commits restores only until Git collects its now unreachable commits; the
# changes themselves stay on main.
#
# Usage: prune-branches.sh [--dry-run]

set -euo pipefail

grace_days=3
main=refs/heads/main

dry_run=0
case "${1:-}" in
	"") ;;
	--dry-run) dry_run=1 ;;
	*)
		echo "usage: prune-branches.sh [--dry-run]" >&2
		exit 2
		;;
esac

if ! git show-ref --verify --quiet "$main"; then
	echo "prune-branches: no local main branch here; without it nothing can be judged" >&2
	exit 2
fi

log="$(git rev-parse --path-format=absolute --git-common-dir)/pruned-branches.log"
cutoff=$(($(date +%s) - grace_days * 86400))

# on_main reports whether everything on the branch is on local main. Any Git
# failure counts as "not on main": the branch stays.
on_main() {
	local merges cherry
	if git merge-base --is-ancestor "$1" "$main" 2>/dev/null; then
		return 0
	fi
	merges="$(git rev-list --merges -n 1 "$main..$1" 2>/dev/null)" || return 1
	[ -z "$merges" ] || return 1
	cherry="$(git cherry "$main" "$1" 2>/dev/null)" || return 1
	case "$cherry" in
		+* | *$'\n'+*) return 1 ;;
	esac
	return 0
}

# last_touched prints the later of the tip's commit time and the time the
# branch name last moved, in seconds since the epoch. Git drops old reflog
# entries, so a missing one means the commit time decides.
last_touched() {
	local entry moved
	entry="$(git reflog show -1 --date=unix --format=%gd "$1" 2>/dev/null || true)"
	moved="${entry##*@\{}"
	moved="${moved%\}}"
	case "$moved" in
		"" | *[!0-9]*) moved=0 ;;
	esac
	echo $((moved > $2 ? moved : $2))
}

deleted=0
in_worktree=0
not_on_main=0
recent=0
refused=0

while IFS=$'\t' read -r ref sha tip_time worktree; do
	[ "$ref" = "$main" ] && continue
	name="${ref#refs/heads/}"
	if [ -n "$worktree" ]; then
		in_worktree=$((in_worktree + 1))
		continue
	fi
	if ! on_main "$ref"; then
		not_on_main=$((not_on_main + 1))
		continue
	fi
	if [ "$(last_touched "$ref" "$tip_time")" -gt "$cutoff" ]; then
		recent=$((recent + 1))
		continue
	fi
	if [ "$dry_run" -eq 1 ]; then
		echo "would prune $name $sha"
		deleted=$((deleted + 1))
		continue
	fi
	if [ "$(git rev-parse --verify --quiet "$ref" || true)" != "$sha" ]; then
		echo "prune-branches: $name moved while this ran; left alone" >&2
		refused=$((refused + 1))
		continue
	fi
	printf '%s %s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$name" "$sha" >> "$log"
	# -D because -d judges against the current branch, not local main; the
	# checks above are the judgement. Git still refuses a checked-out branch.
	if reason="$(git branch -D -- "$name" 2>&1)"; then
		echo "pruned $name $sha"
		deleted=$((deleted + 1))
	else
		echo "prune-branches: Git refused to delete $name: $reason" >&2
		refused=$((refused + 1))
	fi
done < <(git for-each-ref --format='%(refname)%09%(objectname)%09%(committerdate:unix)%09%(worktreepath)' refs/heads)

verb=deleted
[ "$dry_run" -eq 1 ] && verb="would delete"
echo "prune-branches: $verb $deleted; kept $in_worktree in a worktree, $not_on_main not on main, $recent touched in the last $grace_days days"
if [ "$dry_run" -eq 0 ] && [ "$deleted" -gt 0 ]; then
	echo "prune-branches: names and commits are in $log; git branch <name> <commit> restores one while Git still holds the commit"
fi
[ "$refused" -eq 0 ]
