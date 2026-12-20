#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Print whether a release may take GitHub's "Latest" mark: true when its
# version is at least the highest stable release published, false otherwise.
# install.sh and the /releases/latest/download links follow that mark, so a
# maintenance release on an older line, or an older patch on the newest line,
# must never take it from a newer release. Prereleases never take it.
#
# The decision reads GitHub's full published release list. When the list
# cannot be read, or holds no stable release, nothing is printed and the exit
# status is non-zero: a release that cannot tell must not publish with a
# guessed mark either way.
#
# Usage: check-release-latest.sh vX.Y.Z

set -euo pipefail

if [ "$#" -ne 1 ]; then
	echo "usage: $0 vX.Y.Z" >&2
	exit 2
fi
version="$1"
if [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[A-Za-z0-9.-]+$ ]]; then
	echo false
	exit 0
fi
if ! [[ "$version" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
	echo "check-release-latest: version must look like vX.Y.Z (got $version)" >&2
	exit 1
fi
target=("${BASH_REMATCH[@]:1:3}")

listing="$(gh api --hostname github.com --paginate \
	'repos/osauer/canary/releases?per_page=100' \
	--jq '.[] | [.tag_name, .draft, .prerelease] | @tsv')" || {
	echo "check-release-latest: cannot read the published GitHub release list; refusing to guess the Latest mark" >&2
	exit 1
}

# Compare as (major, minor, patch) integers; 10# keeps a leading zero decimal.
newer_than_target=0
stable=0
while IFS=$'\t' read -r tag draft prerelease; do
	[ "$draft" = false ] && [ "$prerelease" = false ] || continue
	[[ "$tag" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] || continue
	stable=$((stable + 1))
	for index in 0 1 2; do
		published=$((10#${BASH_REMATCH[index + 1]}))
		wanted=$((10#${target[index]}))
		if [ "$published" -gt "$wanted" ]; then
			newer_than_target=1
			break
		fi
		[ "$published" -eq "$wanted" ] || break
	done
done <<<"$listing"

if [ "$stable" -eq 0 ]; then
	echo "check-release-latest: GitHub lists no published stable release; refusing to guess the Latest mark" >&2
	exit 1
fi
if [ "$newer_than_target" -eq 1 ]; then
	echo false
else
	echo true
fi
