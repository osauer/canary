#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Refuse a release whose version is on another major than this tree's Go
# module. Release tags are Go module versions, so a v3.x.y tag on a tree
# whose go.mod says /v4 would publish a module version nobody can fetch and
# a v4 binary under a v3 number. v3 gets fixes only, released from a v3
# tree (owner, 2026-12-19 07:36 and 17:34 CET); main releases v4 versions
# only.
#
# Usage: check-release-major.sh vX.Y.Z [go.mod]

set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
	echo "usage: $0 vX.Y.Z [go.mod]" >&2
	exit 2
fi
version="$1"
gomod="${2:-go.mod}"

if ! [[ "$version" =~ ^v([0-9]+)\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$ ]]; then
	echo "check-release-major: version must look like vX.Y.Z (got $version)" >&2
	exit 1
fi
version_major="${BASH_REMATCH[1]}"

module="$(awk '$1 == "module" { print $2; exit }' "$gomod")"
if [ -z "$module" ]; then
	echo "check-release-major: no module line in $gomod" >&2
	exit 1
fi
# A module path without a /vN suffix is major 0 or 1.
if [[ "$module" =~ /v([0-9]+)$ ]]; then
	module_major="${BASH_REMATCH[1]}"
	if [ "$version_major" != "$module_major" ]; then
		echo "check-release-major: $version is a v$version_major release, but this tree is module $module." >&2
		echo "check-release-major: this tree releases v$module_major versions only." >&2
		exit 1
	fi
elif [ "$version_major" -gt 1 ]; then
	echo "check-release-major: $version needs a module path ending in /v$version_major; this tree is module $module." >&2
	exit 1
fi
