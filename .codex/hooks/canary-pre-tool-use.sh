#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
# A PreToolUse hook's standard output is read as its decision. The check only
# blocks (exit 2, reason on standard error), so every byte goes to standard
# error and the hook can never answer for the user.
exec /usr/bin/env bash "$repo_root/claude-plugin/hooks/canary-pre-tool-use.sh" >&2
