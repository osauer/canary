#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The MCP directory listing image: the root Dockerfile builds from the committed tree, and
# the container, run with no network and no credentials, answers MCP
# `initialize` and `tools/list` over stdio.
#
#   scripts/listing-image.sh
#
# Exit status: 0 proven, 1 failed, 2 not run because no Docker engine is
# reachable here. Not run is never a pass.

set -euo pipefail

probe="$(cd "$(dirname "$0")" && pwd)/mcp-stdio-probe.sh"
repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

if ! git cat-file -e HEAD:Dockerfile 2>/dev/null; then
	echo "listing image: HEAD has no Dockerfile at the repository root, so a listing site cannot build this server from the tree" >&2
	exit 1
fi
# not_run says loudly that nothing was proven: the image stays unproven
# until a machine with a container runtime runs this script.
not_run() {
	{
		echo "listing image: NOT RUN: $1."
		echo "listing image: the image was not built or probed: proof pending: first build with a container runtime."
		echo "listing image: scripts/listing-binary_test.sh proves the binary it runs, not the image."
	} >&2
	exit 2
}
if ! command -v docker >/dev/null 2>&1; then
	not_run "no docker command on this machine"
fi
if ! docker info >/dev/null 2>&1; then
	not_run "the docker command cannot reach an engine"
fi

commit="$(git rev-parse --short HEAD)"
tag="canary-listing-check:$commit"
# The build context is the committed tree, as a listing site checks it out.
git archive --format=tar HEAD | docker build --quiet --tag "$tag" - >/dev/null
trap 'docker image rm --force "$tag" >/dev/null 2>&1 || true' EXIT

# No network, no environment, no mounts: the container sees no account,
# no daemon and no credentials.
"$probe" docker run --rm --interactive --network none "$tag"
echo "listing image: $tag built from $commit and answered with no network and no credentials"
