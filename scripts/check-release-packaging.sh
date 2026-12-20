#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

cd "$(dirname "$0")/.."

jobs="${RELEASE_PACKAGING_JOBS:-4}"
case "$jobs" in
'' | *[!0-9]* | 0) echo "check-release-packaging: RELEASE_PACKAGING_JOBS must be a positive integer" >&2; exit 2 ;;
esac

work_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-release-packaging.XXXXXX")"
trap 'rm -rf "$work_root"' EXIT HUP INT TERM

tests=(
	./scripts/build-release-target_test.sh
	./scripts/build-release-artifacts_test.sh
	./scripts/build-mcpb_test.sh
	./scripts/install_test.sh
	./scripts/registry-publish-verify-first_test.sh
	./scripts/check-public-self-update_test.sh
	./scripts/lib-daemon-control_test.sh
	./scripts/release-smoke_test.sh
)

run_batch() {
	local test name log failed=0 index
	local -a pids=() names=() logs=()
	for test in "$@"; do
		name="${test##*/}"
		log="$work_root/$name.log"
		"$test" >"$log" 2>&1 &
		pids+=("$!")
		names+=("$name")
		logs+=("$log")
	done
	for ((index = 0; index < ${#pids[@]}; index++)); do
		if wait "${pids[$index]}"; then
			cat "${logs[$index]}"
		else
			cat "${logs[$index]}" >&2
			echo "check-release-packaging: ${names[$index]} failed" >&2
			failed=1
		fi
	done
	return "$failed"
}

batch=()
for test in "${tests[@]}"; do
	batch+=("$test")
	if [ "${#batch[@]}" -eq "$jobs" ]; then
		run_batch "${batch[@]}"
		batch=()
	fi
done
if [ "${#batch[@]}" -gt 0 ]; then
	run_batch "${batch[@]}"
fi

grep -Fq 'blob/$version/PRIVACY.md' scripts/build-mcpb.sh || {
	echo "check-release-packaging: MCP bundle privacy policy is not pinned to the release tag" >&2
	exit 1
}

echo "check-release-packaging: OK"
