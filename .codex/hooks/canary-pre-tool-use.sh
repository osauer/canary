#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
exec /usr/bin/env bash "$repo_root/claude-plugin/hooks/canary-pre-tool-use.sh"
