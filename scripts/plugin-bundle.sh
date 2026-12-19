#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Copy the Claude Code plugin's files from their sources at the repository
# root into claude-plugin/, or with --check report any copy that differs.
#
# The root files stay the sources: the release pipeline stamps and tags
# .claude-plugin/plugin.json, the Codex hook and the hook tests run hooks/,
# and install-skill reads skills/canary. claude-plugin/ holds regular files
# because Anthropic's directory and `claude plugin validate` do not follow
# symlinks. claude-plugin/.mcp.json, README.md and LICENSE are its own.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
bundle="$repo_root/claude-plugin"

files=(
	.claude-plugin/plugin.json
	hooks/hooks.json
	hooks/pre-tool-use.sh
	hooks/canary-pre-tool-use.sh
	hooks/session-start.sh
	scripts/canary-mcp.sh
	skills/canary/SKILL.md
	skills/canary/LICENSE
)

# The listing icon; its source is the paired app's icon.
icon_src=web/app/icon-512.png
icon_dst=.claude-plugin/icon.png

mode() {
	if [ -x "$1" ]; then echo 0755; else echo 0644; fi
}

check=0
[ "${1:-}" = "--check" ] && check=1

status=0
pairs=()
for rel in "${files[@]}"; do
	pairs+=("$rel|$rel")
done
pairs+=("$icon_src|$icon_dst")
for pair in "${pairs[@]}"; do
	src="$repo_root/${pair%%|*}"
	rel="${pair#*|}"
	dst="$bundle/$rel"
	if [ "$check" -eq 1 ]; then
		if [ -L "$dst" ] || [ ! -f "$dst" ] || ! cmp -s "$src" "$dst" || [ "$(mode "$src")" != "$(mode "$dst")" ]; then
			echo "plugin-bundle: claude-plugin/$rel differs from ${pair%%|*}" >&2
			status=1
		fi
		continue
	fi
	mkdir -p "$(dirname "$dst")"
	rm -f "$dst"
	install -m "$(mode "$src")" "$src" "$dst"
done
exit "$status"
