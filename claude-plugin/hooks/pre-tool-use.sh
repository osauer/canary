#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# PreToolUse entry for the Canary Claude Code plugin. Claude Code reads a
# PreToolUse hook's standard output as its decision. Canary's check only
# blocks: exit 2 with the reason on standard error. This entry sends every
# byte of it to standard error, so the hook can never answer for the user.
exec bash "${CLAUDE_PLUGIN_ROOT}/hooks/canary-pre-tool-use.sh" >&2
