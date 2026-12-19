#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Render the canonical GitHub release body from an explicit CHANGELOG and
# release-notes template. Callers choose the authority for those two inputs;
# release publication uses the release source, while verification materializes
# both blobs from the immutable release tag.

set -euo pipefail

if [ "$#" -ne 4 ]; then
	echo "usage: $0 vX.Y.Z CHANGELOG.md release-notes-template.md output" >&2
	exit 2
fi

version="$1"
changelog="$2"
template="$3"
output="$4"

if ! [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$ ]]; then
	echo "render-release-notes: version must look like vX.Y.Z (got $version)" >&2
	exit 1
fi
for input in "$changelog" "$template"; do
	if [ ! -f "$input" ] || [ -L "$input" ]; then
		echo "render-release-notes: input is missing or unsafe: $input" >&2
		exit 1
	fi
done

output_dir="$(dirname -- "$output")"
if [ ! -d "$output_dir" ] || [ -L "$output_dir" ]; then
	echo "render-release-notes: output directory is missing or unsafe: $output_dir" >&2
	exit 1
fi
if { [ -e "$output" ] || [ -L "$output" ]; } \
	&& { [ ! -f "$output" ] || [ -L "$output" ]; }; then
	echo "render-release-notes: output is unsafe: $output" >&2
	exit 1
fi

highlights="$(mktemp "$output_dir/canary-release-highlights.XXXXXX")"
rendered="$(mktemp "$output_dir/canary-release-notes.XXXXXX")"
cleanup() {
	rm -f "$highlights" "$rendered"
}
trap cleanup EXIT HUP INT TERM

major="${version#v}"
major="${major%%.*}"
awk -v ver="$version" '
	/^## v[0-9]/ {
		if (in_ver) exit
		in_ver = ($0 ~ "^## " ver " ")
		next
	}
	in_ver && /^### What.s new$/ { in_new=1; next }
	in_ver && in_new && /^###/ { exit }
	in_new
' "$changelog" >"$highlights"

awk -v ver="$version" -v major="$major" -v hf="$highlights" '
	{ gsub(/__VERSION__/, ver) }
	/__HIGHLIGHTS__/ {
		while ((getline line < hf) > 0) print line
		close(hf)
		next
	}
	/__GO_INSTALL__/ {
		# The module moved to /v3 at v3.38.0 (owner instruction 2026-11-15
		# 20:03 CET) and to /v4 at v4.0.0 (owner decision 2026-12-19 07:36
		# CET); from v3.38.0 a release tag is also its Go module version.
		split(substr(ver, 2), part, ".")
		if (major == 2) print "- **`go install` (maintained v2 line)**: `go install github.com/osauer/canary/v2/cmd/canary@" ver "` (or `@latest`)."
		else if (major >= 4) print "- **Go module**: `go get github.com/osauer/canary/v" major "@" ver "` for the daemon client (`pkg/canary`) and `pkg/ibkr`. Install the binary with the signed installer or the release assets above."
		else if (part[2] + 0 >= 38) print "- **Go module**: `go get github.com/osauer/canary/v3@" ver "` for the daemon client and `pkg/ibkr`. Install the binary with the signed installer or the release assets above."
		else print "- **Go module and source-built CLI**: product v3 and later ship through the signed installer and release assets above. The public Go module remains on its maintained v2 line; `go install github.com/osauer/canary/v2/cmd/canary@latest` installs the newest v2 release, not this product release."
		next
	}
	{ print }
' "$template" >"$rendered"

awk -v ver="$version" '
	/^## v[0-9]/ {
		in_section = ($0 ~ "^## " ver " ")
		skip=0
		if (in_section) next
	}
	in_section && /^### What.s new$/ { skip=1; next }
	in_section && skip && /^### / { skip=0 }
	in_section && !skip
' "$changelog" >>"$rendered"

mv -f "$rendered" "$output"
rendered=""
