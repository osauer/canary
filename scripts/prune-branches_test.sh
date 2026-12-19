#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for prune-branches.sh: a branch goes only when its work is on
# local main, no worktree has it checked out and nobody touched it within the
# grace period. Everything else stays, and every deletion is logged with its
# commit so the name can be restored.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
pruner="$repo_root/scripts/prune-branches.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-prune-branches-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null

fail() {
	echo "prune-branches test: $*" >&2
	exit 1
}

repo="$test_root/repo"
old="2020-01-01T00:00:00+0000"

g() {
	git -C "$repo" "$@"
}

# Git stamps commits and branch moves with the committer date, so a fixture
# step run through g_old looks years old to the pruner.
g_old() {
	GIT_AUTHOR_DATE="$old" GIT_COMMITTER_DATE="$old" git -C "$repo" "$@"
}

commit_old() {
	printf '%s\n' "$1" > "$repo/$1"
	g add "$1"
	g_old commit -q -m "$1"
}

has_branch() {
	g show-ref --verify --quiet "refs/heads/$1"
}

git init -q -b main "$repo"
g config user.name "Prune Test"
g config user.email "prune@example.invalid"
g config commit.gpgsign false

commit_old base
base_sha="$(g rev-parse HEAD)"
g_old branch merged-in-worktree

# The same change on main under another commit: made on the branch, then
# cherry-picked onto a main that has moved on.
g_old switch -q -c picked-old
commit_old picked
g_old switch -q main
commit_old moved-on
g_old cherry-pick picked-old >/dev/null

# Merged, and ahead of the commit the pruner is later started from.
g_old branch merged-old

# Not on main.
g_old switch -q -c unmerged-old "$base_sha"
commit_old unmerged

# Its one change is on main, but the branch also merged main in: the merge
# commit may hold work `git cherry` cannot see, so the branch stays.
g_old switch -q -c merged-main-in "$base_sha"
commit_old side
g_old merge -q --no-ff -m "merge main" main
g_old switch -q main
g_old cherry-pick "merged-main-in^1" >/dev/null

# Merged, with a tip from today.
g switch -q -c merged-recent
printf 'recent\n' > "$repo/recent"
g add recent
g commit -q -m recent
g switch -q main
g merge -q --ff-only merged-recent

# Created just now at an old merged commit: a session that has only started.
g branch named-recent "$base_sha"

g worktree add -q "$test_root/wt" merged-in-worktree

merged_old_sha="$(g rev-parse merged-old)"
picked_old_sha="$(g rev-parse picked-old)"
log="$(g rev-parse --path-format=absolute --git-common-dir)/pruned-branches.log"
keep="main unmerged-old merged-main-in merged-recent named-recent merged-in-worktree"

# A dry run names what would go and deletes nothing.
dry="$(cd "$repo" && "$pruner" --dry-run)"
for name in merged-old picked-old; do
	printf '%s\n' "$dry" | grep -q "would prune $name " || fail "dry run did not name $name: $dry"
	has_branch "$name" || fail "dry run deleted $name"
done
for name in $keep; do
	if printf '%s\n' "$dry" | grep -q "would prune $name "; then
		fail "dry run named $name: $dry"
	fi
done
[ ! -e "$log" ] || fail "dry run wrote the restore log"

# The real run, started from a worktree that sits behind main: what goes is
# judged against local main, never against the branch the run starts from.
out="$(cd "$test_root/wt" && "$pruner")"
has_branch merged-old && fail "merged-old survived: $out"
has_branch picked-old && fail "picked-old (same change on main) survived: $out"
for name in $keep; do
	has_branch "$name" || fail "$name was deleted: $out"
done
grep -q "merged-old $merged_old_sha" "$log" || fail "restore log lacks merged-old with its commit: $(cat "$log")"
grep -q "picked-old $picked_old_sha" "$log" || fail "restore log lacks picked-old with its commit: $(cat "$log")"
printf '%s\n' "$out" | grep -q 'deleted 2' || fail "summary did not count 2 deletions: $out"

# A second run finds nothing left to delete.
again="$(cd "$repo" && "$pruner")"
printf '%s\n' "$again" | grep -q 'deleted 0' || fail "second run deleted something: $again"

# Without a local main there is nothing to judge by: refuse, delete nothing.
bare="$test_root/no-main"
git init -q -b trunk "$bare"
git -C "$bare" config user.name "Prune Test"
git -C "$bare" config user.email "prune@example.invalid"
git -C "$bare" commit -q --allow-empty -m base
GIT_COMMITTER_DATE="$old" git -C "$bare" branch other
status=0
(cd "$bare" && "$pruner") >"$test_root/no-main.out" 2>&1 || status=$?
[ "$status" -eq 2 ] || fail "no local main: exit $status, want 2: $(cat "$test_root/no-main.out")"
git -C "$bare" show-ref --verify --quiet refs/heads/other || fail "no local main: a branch was deleted"

echo "prune-branches test: OK"
