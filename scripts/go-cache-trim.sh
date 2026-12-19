#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# go-cache-trim.sh — keep the shared Go build cache to what the last day used.
#
# Go deletes a cache entry only after five unused days, and the horizon has no
# setting. Gates across many worktrees and three repositories write about
# 35 GB a day, so on 2026-12-19 the cache held 162 GB and the volume that also
# holds the live daemon.db had 4% free. Go refreshes an entry's mtime when it
# uses one, so an entry older than a day was not used that day; removing it
# costs at most one rebuild. A missing entry is a cache miss to Go.
#
# Run daily by the launchd agent dev.osauer.go-cache-trim.
set -euo pipefail

cache="$(go env GOCACHE)"
case "$cache" in
    */go-build) ;;
    *) echo "go-cache-trim: GOCACHE '$cache' is not a go-build directory; nothing removed" >&2; exit 1 ;;
esac
[ -d "$cache" ] || exit 0

before="$(du -sk "$cache" | cut -f1)"
# Only cache entries (<hash>-a action records, <hash>-d outputs) in the
# two-hex-digit subdirectories; trim.txt, README and the directories stay.
find "$cache" -mindepth 2 -maxdepth 2 -type f -mtime +1 \( -name '*-a' -o -name '*-d' \) -delete
after="$(du -sk "$cache" | cut -f1)"
echo "$(date '+%Y-%m-%d %H:%M %Z') go-cache-trim: $((before / 1048576)) GB -> $((after / 1048576)) GB"
