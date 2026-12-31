#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Prove that the compact current test spine still detects selected historical
# production regressions. Each case extracts committed HEAD, overlays only the
# focused spine, applies the current equivalent of one historical bug, and
# requires the named test to fail for the expected reason. No live Gateway is
# involved.
#
# Code moves under the patches. A patch that stopped applying is carried over
# by internal/cmd/spine-rebase when only the place of the defect changed, and a
# test that moved is followed when its name stands once. The modes differ in
# what they do with that:
#
#   (none)           prove every case at HEAD, carrying patches over in memory
#   --contract-only  check the index without running a test: every patch
#                    applies, or can be carried over and still compiles
#   --rewrite        write what was carried over to the working tree, each case
#                    only after its test was seen to catch the defect again
#
# Only --rewrite changes a tracked file. A check that did would change a commit
# or a release behind its author's back.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
manifest="$repo_root/scripts/regression-spine.tsv"
mode=prove
case "${1:-}" in
"") ;;
--contract-only) mode=contract ;;
--rewrite) mode=rewrite ;;
*) echo "usage: scripts/test-regression-spine.sh [--contract-only|--rewrite]" >&2; exit 2 ;;
esac

if [ ! -f "$manifest" ] || [ -L "$manifest" ]; then
	echo "regression-spine: manifest is missing or unsafe" >&2
	exit 1
fi

candidate=$(git -C "$repo_root" rev-parse --verify HEAD)
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-regression-spine.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT HUP INT TERM
tree_index="$test_root/index"
# The index, not the working tree: other sessions edit a shared checkout. It is
# read from a copy, because write-tree locks the index it reads and a git
# status beside it does too. The hosted proof is of the commit itself.
if [ "$mode" = prove ]; then
	tree=$(git -C "$repo_root" rev-parse --verify "$candidate^{tree}")
else
	cp "$(git -C "$repo_root" rev-parse --path-format=absolute --git-path index)" "$tree_index"
	tree=$(GIT_INDEX_FILE="$tree_index" git -C "$repo_root" write-tree)
fi
GIT_INDEX_FILE="$tree_index" git -C "$repo_root" read-tree "$tree"

# plant_defect ID PATCH unpacks the tree under test and applies the patch.
plant_defect() {
	# Archive the tree once, to a file. Piped into bsdtar, git archive can die
	# of SIGPIPE: tar exits at the end-of-archive records while the writer still
	# holds trailing padding, and pipefail turns that into a failed gate.
	if [ ! -f "$test_root/tree.tar" ]; then
		git -C "$repo_root" archive -o "$test_root/tree.tar" "$tree"
	fi
	mkdir -p "$test_root/$1"
	tar -xf "$test_root/tree.tar" -C "$test_root/$1"
	# A Git hook exports the repository it runs for; the copy is not that one.
	# shellcheck disable=SC2046
	(unset $(git rev-parse --local-env-vars) && cd "$test_root/$1" && git apply "$2")
}

cases=0
while IFS=$'\t' read -r id fix mutation_patch package test_name expected_failure extra; do
	case "$id" in "" | \#*) continue ;; esac
	if [ -n "${extra:-}" ] \
		|| ! [[ "$id" =~ ^[a-z0-9][a-z0-9-]{0,63}$ ]] \
		|| ! [[ "$fix" =~ ^[0-9a-f]{40}$ ]] \
		|| ! [[ "$mutation_patch" =~ ^scripts/regression-spine/[a-z0-9-]+\.patch$ ]] \
		|| ! [[ "$package" =~ ^\./[A-Za-z0-9_./-]+$ ]] \
		|| ! [[ "$test_name" =~ ^Test[A-Za-z0-9_]+$ ]] \
		|| ! [[ "$expected_failure" =~ ^Test[A-Za-z0-9_/]+$ ]]; then
		echo "regression-spine: malformed manifest row for ${id:-unknown}" >&2
		exit 1
	fi
	git -C "$repo_root" cat-file -e "$fix^{commit}" 2>/dev/null || {
		echo "regression-spine: missing fix commit for $id" >&2
		exit 1
	}
	git -C "$repo_root" merge-base --is-ancestor "$fix" "$candidate" || {
		echo "regression-spine: fix $id is not an ancestor of candidate HEAD" >&2
		exit 1
	}
	if [ ! -f "$repo_root/$mutation_patch" ] || [ -L "$repo_root/$mutation_patch" ]; then
		echo "regression-spine: mutation patch is missing or unsafe for $id" >&2
		exit 1
	fi
	if grep -Eq '^diff --git a/.*_test\.go b/' "$repo_root/$mutation_patch" \
		|| ! grep -Eq '^diff --git a/.*\.go b/.*\.go$' "$repo_root/$mutation_patch"; then
		echo "regression-spine: $id mutation must touch production Go only" >&2
		exit 1
	fi
	if ! GIT_INDEX_FILE="$tree_index" git -C "$repo_root" apply --cached --check "$mutation_patch" 2>/dev/null; then
		carried="$test_root/$id.patch"
		person="regression-spine: the code in which $id plants its defect was rewritten, so a person must decide: if the defect can still be made there, write it anew in $mutation_patch and run make regression-spine-check; if it cannot, remove the case from scripts/regression-spine.tsv"
		if ! (cd "$repo_root" && GOFLAGS='' go run ./internal/cmd/spine-rebase -tree "$tree" -patch "$mutation_patch") \
			</dev/null >"$carried" 2>"$test_root/why"; then
			{ echo "$person"; sed '/^exit status/d; s/^/  /' "$test_root/why"; } >&2
			exit 1
		fi
		# A renamed identifier leaves a patch that applies and does not compile.
		# Said here, or only the hosted proof would find it.
		plant_defect "$id" "$carried"
		if ! (cd "$test_root/$id" && sed -n 's|^+++ b/\(.*\)/[^/]*$|./\1|p' "$carried" | sort -u \
			| xargs go build -trimpath) >"$test_root/why" 2>&1; then
			{ echo "$person"; echo "  the defect no longer compiles where the code moved to:"; sed 's/^/  /' "$test_root/why"; } >&2
			exit 1
		fi
		rm -rf "${test_root:?}/$id"
		# Standard error, because the commit hook shows nothing else.
		echo "regression-spine: $id follows the moved code to $(sed -n 's|^+++ b/||p' "$carried" | paste -sd ' ' -)" >&2
	fi
	# The test must sit in the named package itself: a parent directory must not
	# answer for a package that moved. A test that moved is followed when one
	# package alone holds its name.
	if ! git -C "$repo_root" grep -q "^func $test_name(" "$tree" -- ":(glob)${package#./}/*_test.go"; then
		holders=$(git -C "$repo_root" grep -l "^func $test_name(" "$tree" -- '*_test.go' | sed 's|^[^:]*:\(.*\)/[^/]*$|./\1|' | sort -u) || true
		if ! [[ "$holders" =~ ^\./[A-Za-z0-9_./-]+$ ]]; then
			echo "regression-spine: current suite is missing $test_name" >&2
			exit 1
		fi
		echo "$holders" >"$test_root/$id.package"
		echo "regression-spine: $id follows $test_name to $holders" >&2
	fi
	cases=$((cases + 1))
done <"$manifest"
if [ "$cases" -eq 0 ]; then
	echo "regression-spine: manifest has no cases" >&2
	exit 1
fi
moved=$(find "$test_root" -maxdepth 1 \( -name '*.patch' -o -name '*.package' \) | sed 's|.*/||; s|\.[a-z]*$||' | sort -u)
if [ "$mode" = contract ]; then
	if [ -n "$moved" ]; then
		echo "regression-spine: these cases still hold; make regression-spine-rebase writes their new places down" >&2
	fi
	echo "regression-spine contract: OK ($cases cases)"
	exit 0
fi

# Prepare the shared tree archive once before spawning parallel workers.
if [ ! -f "$test_root/tree.tar" ]; then
	git -C "$repo_root" archive -o "$test_root/tree.tar" "$tree"
fi

run_spine_case() {
	local id="$1" patch_file="$2" package="$3" test_name="$4" expected_failure="$5"
	local log_file="$test_root/$id.log"
	local rc_file="$test_root/$id.rc"
	if ! plant_defect "$id" "$patch_file"; then
		echo "regression-spine: $id historical mutation no longer applies" >"$log_file"
		echo 2 >"$rc_file"
		return 0
	fi
	set +e
	(cd "$test_root/$id" && go test -count=1 -run "^${test_name}$" "$package") >"$log_file" 2>&1
	local status=$?
	set -e
	rm -rf "${test_root:?}/$id"
	if [ "$status" -eq 0 ]; then
		echo "regression-spine: SURVIVED $id ($test_name passed historical regression)" >"$log_file"
		echo 3 >"$rc_file"
		return 0
	fi
	if ! grep -Fq -- "--- FAIL: $expected_failure" "$log_file"; then
		echo 4 >"$rc_file"
		return 0
	fi
	echo 0 >"$rc_file"
}

cores=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
default_jobs=$((cores < 6 ? cores : 6))
jobs=${SPINE_JOBS:-$default_jobs}
[ "$mode" = rewrite ] && jobs=1

case_ids=()
pids=()
while IFS=$'\t' read -r id fix mutation_patch package test_name expected_failure extra; do
	case "$id" in "" | \#*) continue ;; esac
	if [ "$mode" = rewrite ] && ! grep -Fxq -- "$id" <<<"$moved"; then
		continue
	fi
	patch_file="$repo_root/$mutation_patch"
	[ ! -f "$test_root/$id.patch" ] || patch_file="$test_root/$id.patch"
	[ ! -f "$test_root/$id.package" ] || package=$(cat "$test_root/$id.package")
	case_ids+=("$id|$mutation_patch|$package|$expected_failure")
	run_spine_case "$id" "$patch_file" "$package" "$test_name" "$expected_failure" &
	pids+=("$!")
	if [ "${#pids[@]}" -ge "$jobs" ]; then
		wait "${pids[0]}"
		pids=("${pids[@]:1}")
	fi
done <"$manifest"
for pid in ${pids[@]+"${pids[@]}"}; do
	wait "$pid"
done

killed=0
for entry in ${case_ids[@]+"${case_ids[@]}"}; do
	IFS='|' read -r id mutation_patch package expected_failure <<<"$entry"
	rc=$(cat "$test_root/$id.rc" 2>/dev/null || echo 1)
	log_file="$test_root/$id.log"
	if [ "$rc" -ne 0 ]; then
		if [ "$rc" -eq 4 ]; then
			echo "regression-spine: $id failed for an unexpected reason" >&2
			sed -n '1,120p' "$log_file" >&2
		else
			cat "$log_file" >&2
		fi
		exit 1
	fi
	echo "regression-spine: KILLED $id via $expected_failure"
	killed=$((killed + 1))
	if [ "$mode" = rewrite ]; then
		if [ -f "$test_root/$id.patch" ]; then
			cat "$test_root/$id.patch" >"$repo_root/$mutation_patch"
			echo "regression-spine: rewrote $mutation_patch"
		fi
		if [ -f "$test_root/$id.package" ]; then
			awk -F '\t' -v OFS='\t' -v id="$id" -v package="$package" '$1 == id { $4 = package } { print }' "$manifest" >"$test_root/manifest"
			mv "$test_root/manifest" "$manifest"
			echo "regression-spine: $id names $package in scripts/regression-spine.tsv"
		fi
	fi
done

if [ "$mode" = rewrite ]; then
	echo "regression-spine: OK ($killed of $cases cases moved; review and stage what was written)"
	exit 0
fi
echo "regression-spine: OK ($killed/$cases historical regressions killed)"
