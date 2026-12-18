#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Directory-listing readiness of the Claude Code plugin in claude-plugin/.
#
# Anthropic's directory reads only the submitted plugin folder from the
# GitHub archive and refuses or holds what it cannot inspect. Each check
# below is one rule of its pre-submission checklist
# (https://claude.com/docs/plugins/pre-submission-checklist, read
# 2026-12-18 20:00 CET) that this folder can break:
#
#   Blocks: a symlink the plugin loads, a macOS or Windows system file, no
#   README of 40 words outside code blocks, no LICENSE, an MCP or hook
#   command with a variable other than ${CLAUDE_PLUGIN_ROOT}, a command
#   substitution or a path climbing out of the folder, an unpinned package
#   launcher.
#   Held for a reviewer: an MCP server started through a shell, a file over
#   256 KiB, more than 512 files, a binary file.
#
# It also proves the copies match their sources at the repository root
# (scripts/plugin-bundle.sh) and that the launcher starts when executed
# directly. The portal's own Validate step runs on a pushed commit; this
# test is its local stand-in.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
bundle="$repo_root/claude-plugin"
failures=0

fail() {
	echo "plugin-listing: $*" >&2
	failures=$((failures + 1))
}

[ -d "$bundle" ] || { echo "plugin-listing: $bundle is missing" >&2; exit 1; }

# Regular files only: the directory does not follow symlinks.
while IFS= read -r link; do
	fail "symlink ${link#"$repo_root"/} (the directory blocks a symlink the plugin loads; run make plugin-bundle)"
done < <(find "$bundle" -type l)

# No OS system files.
while IFS= read -r junk; do
	fail "system file ${junk#"$repo_root"/} must not be in the plugin folder"
done < <(find "$bundle" \( -name .DS_Store -o -name Thumbs.db -o -name desktop.ini -o -name __MACOSX \))

# Copies match their root sources, byte for byte and in mode.
if ! "$repo_root/scripts/plugin-bundle.sh" --check; then
	fail "claude-plugin/ differs from its sources; run make plugin-bundle"
fi

# Manifest.
manifest="$bundle/.claude-plugin/plugin.json"
if [ -f "$manifest" ] && [ ! -L "$manifest" ]; then
	jq -e . "$manifest" >/dev/null 2>&1 || fail "plugin.json is not valid JSON"
	name="$(jq -r '.name // empty' "$manifest")"
	[[ "$name" =~ ^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$ ]] || fail "plugin name \"$name\" must be lowercase letters, digits and hyphens"
	for field in description version author license; do
		jq -e --arg f "$field" '.[$f] != null and .[$f] != ""' "$manifest" >/dev/null 2>&1 || fail "plugin.json lacks $field"
	done
else
	fail "claude-plugin/.claude-plugin/plugin.json must be a regular file"
fi

# README of at least 40 words outside fenced code blocks, and a LICENSE.
readme="$bundle/README.md"
if [ -f "$readme" ]; then
	words="$(awk '/^[[:space:]]*(```|~~~)/ { fence = !fence; next } !fence' "$readme" | wc -w | tr -d ' ')"
	[ "$words" -ge 40 ] || fail "README.md has $words words outside code blocks; the directory needs 40"
	grep -q 'https://osauer.dev/canary/privacy/' "$readme" || fail "README.md must link the privacy notice at https://osauer.dev/canary/privacy/"
else
	fail "claude-plugin/README.md is missing (the directory shows it as the listing description)"
fi
[ -f "$bundle/LICENSE" ] || fail "claude-plugin/LICENSE is missing"

# Size, count and type limits.
count=0
while IFS= read -r file; do
	count=$((count + 1))
	rel="${file#"$bundle"/}"
	size="$(wc -c < "$file" | tr -d ' ')"
	[ "$size" -lt 262144 ] || fail "$rel is $size bytes; the directory holds files of 256 KiB or more"
	if ! LC_ALL=C tr -d '\000' < "$file" | cmp -s - "$file"; then
		fail "$rel is binary; the directory holds binary files"
	fi
done < <(find "$bundle" -type f)
[ "$count" -le 512 ] || fail "$count files; the directory holds a plugin of more than 512"

# Commands: paths only from ${CLAUDE_PLUGIN_ROOT}, no other variable, no
# command substitution, no climbing out, no package launcher; the MCP
# server is a file in the plugin executed directly, not through a shell.
check_command() {
	local where="$1" cmd="$2" stripped ref
	stripped="${cmd//\$\{CLAUDE_PLUGIN_ROOT\}/}"
	[[ "$stripped" == *'$'* ]] && fail "$where command uses a variable other than \${CLAUDE_PLUGIN_ROOT} or a substitution: $cmd"
	[[ "$cmd" == *'..'* ]] && fail "$where command climbs out of the plugin folder: $cmd"
	[[ "$cmd" =~ (^|[[:space:]/])(npx|bunx|pnpm|yarn|uvx|pipx|uv)([[:space:]]|$) ]] && fail "$where command runs a package launcher: $cmd"
	while IFS= read -r ref; do
		[ -n "$ref" ] || continue
		[ -f "$bundle/$ref" ] || fail "$where command names \${CLAUDE_PLUGIN_ROOT}/$ref, which is not in the plugin folder"
	done < <(grep -o '\${CLAUDE_PLUGIN_ROOT}/[A-Za-z0-9._/-]*' <<<"$cmd" | sed 's|^\${CLAUDE_PLUGIN_ROOT}/||')
}

mcp="$bundle/.mcp.json"
if jq -e '.mcpServers | type == "object" and length > 0' "$mcp" >/dev/null 2>&1; then
	while IFS=$'\t' read -r server command; do
		check_command ".mcp.json $server" "$command"
		case "$command" in
		'${CLAUDE_PLUGIN_ROOT}/'*)
			[ -x "$bundle/${command#'${CLAUDE_PLUGIN_ROOT}/'}" ] || fail ".mcp.json $server: $command is not executable"
			;;
		*) fail ".mcp.json $server must run a file in the plugin directly (\${CLAUDE_PLUGIN_ROOT}/...), not \"$command\"; a shell launch is held for a reviewer" ;;
		esac
		args="$(jq -r --arg s "$server" '.mcpServers[$s].args // [] | join(" ")' "$mcp")"
		check_command ".mcp.json $server args" "$args"
	done < <(jq -r '.mcpServers | to_entries[] | [.key, .value.command] | @tsv' "$mcp")
else
	fail ".mcp.json declares no MCP server"
fi

hooks="$bundle/hooks/hooks.json"
if jq -e '.hooks | type == "object"' "$hooks" >/dev/null 2>&1; then
	while IFS= read -r command; do
		check_command "hooks.json" "$command"
	done < <(jq -r '.hooks[][].hooks[].command' "$hooks")
else
	fail "hooks/hooks.json lacks a top-level hooks object"
fi

# No script in the folder reaches above it.
while IFS= read -r hit; do
	fail "path climbs out of the plugin folder: ${hit#"$bundle"/}"
done < <(grep -rnE '(^|[^.])\.\./' "$bundle" --include='*.sh' --include='*.json' || true)

# The launcher runs when executed directly, as .mcp.json starts it.
launcher="$bundle/scripts/canary-mcp.sh"
if [ -x "$launcher" ]; then
	tmp="$(mktemp -d "${TMPDIR:-/tmp}/canary-plugin-listing.XXXXXX")"
	trap 'rm -rf "$tmp"' EXIT HUP INT TERM
	printf '#!/bin/sh\nprintf "fake:%%s\\n" "$1"\n' > "$tmp/canary"
	chmod 0755 "$tmp/canary"
	got="$(HOME="$tmp/home" PATH=/usr/bin:/bin CLAUDE_PLUGIN_ROOT="$bundle" CANARY_BIN="$tmp/canary" "$launcher" 2>&1)" || true
	[ "$got" = "fake:mcp" ] || fail "launcher executed directly printed \"$got\", want \"fake:mcp\""
else
	fail "claude-plugin/scripts/canary-mcp.sh is missing or not executable"
fi

# The site serves a privacy notice at the address the README names.
privacy_page="$repo_root/docs/privacy/index.html"
if [ -f "$privacy_page" ]; then
	grep -q 'github.com/osauer/canary/blob/main/PRIVACY.md' "$privacy_page" || fail "docs/privacy/index.html must lead to PRIVACY.md"
else
	fail "docs/privacy/index.html is missing (https://osauer.dev/canary/privacy/)"
fi

if [ "$failures" -gt 0 ]; then
	echo "plugin-listing: $failures failure(s)" >&2
	exit 1
fi
echo "plugin-listing: claude-plugin/ meets the directory's checklist rules checked here"
