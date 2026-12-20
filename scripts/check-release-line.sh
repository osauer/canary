#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Print the branch a release version is cut from. The newest major line
# releases from main; every older major releases from release/<major>.x.
#
# The newest major is the higher of this tree's module major (go.mod) and the
# highest major among the stable release tags this clone knows. The tags are
# what let a maintenance branch, whose go.mod names its own older major, map
# its versions to itself without an edit; go.mod covers main between a new
# major's first commit and its first tag. A version above the newest major
# has no line yet and is refused.
#
# Usage: check-release-line.sh vX.Y.Z

set -euo pipefail

if [ "$#" -ne 1 ]; then
	echo "usage: $0 vX.Y.Z" >&2
	exit 2
fi
version="$1"
if ! [[ "$version" =~ ^v([0-9]+)\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$ ]]; then
	echo "check-release-line: version must look like vX.Y.Z (got $version)" >&2
	exit 1
fi
version_major=$((10#${BASH_REMATCH[1]}))

root="$(git rev-parse --show-toplevel)" || {
	echo "check-release-line: not inside a git checkout" >&2
	exit 1
}
module="$(awk '$1 == "module" { print $2; exit }' "$root/go.mod")" || {
	echo "check-release-line: cannot read $root/go.mod" >&2
	exit 1
}
if [ -z "$module" ]; then
	echo "check-release-line: no module line in $root/go.mod" >&2
	exit 1
fi
# A module path without a /vN suffix is major 0 or 1.
newest=1
if [[ "$module" =~ /v([0-9]+)$ ]]; then
	newest=$((10#${BASH_REMATCH[1]}))
fi

tags="$(git -C "$root" tag --list 'v[0-9]*')" || {
	echo "check-release-line: cannot list release tags" >&2
	exit 1
}
while IFS= read -r tag; do
	[[ "$tag" =~ ^v([0-9]+)\.[0-9]+\.[0-9]+$ ]] || continue
	newest=$((10#${BASH_REMATCH[1]} > newest ? 10#${BASH_REMATCH[1]} : newest))
done <<<"$tags"

if [ "$version_major" -gt "$newest" ]; then
	echo "check-release-line: $version is above the newest major line v$newest; no branch releases it" >&2
	exit 1
fi
if [ "$version_major" -eq "$newest" ]; then
	echo main
else
	echo "release/$version_major.x"
fi
