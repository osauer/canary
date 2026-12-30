#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Refuse to start a gate when the disk is nearly full.
#
#   scripts/gate-disk-check.sh
#
# A gate writes gigabytes of compiled packages, test binaries and scratch
# stores, and on a developer machine the live daemon's store may share the
# disk: a store that cannot write blocks its orders. So no gate starts with
# less than 20 GB free where Go keeps its build cache. The refusal names the
# free space and the size of that cache, which is usually what filled the disk.
#
# A hosted runner has no daemon and may start with less, so it is not checked.

set -euo pipefail

least_gb=20

[[ -z "${GITHUB_ACTIONS:-}" ]] || exit 0

cache=$(go env GOCACHE)
volume=$cache
[[ -d "$volume" ]] || volume=.
free_kb=$(df -Pk "$volume" | awk 'NR == 2 { print $4 }')
if [[ ! "$free_kb" =~ ^[0-9]+$ ]]; then
	echo "gate-disk-check: cannot read the free space of $volume" >&2
	exit 1
fi
[[ "$free_kb" -lt $((least_gb * 1024 * 1024)) ]] || exit 0

size=unknown
[[ ! -d "$cache" ]] || size=$(du -sh "$cache" 2>/dev/null | awk '{ print $1 }') || true
echo "gate-disk-check: $((free_kb / 1024 / 1024)) GB free, a gate needs $least_gb GB; the Go build cache ($cache) holds ${size:-unknown}. Free some space first." >&2
exit 1
