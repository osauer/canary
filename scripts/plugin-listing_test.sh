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
#   Held for a reviewer: an MCP server started through a shell, a file of
#   256 KiB or more that is not an image, more than 512 files, a binary file.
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

hooks="$bundle/hooks/hooks.json"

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
	case "$rel" in
	*.png | *.jpg | *.jpeg | *.gif | *.webp) ;;
	*)
		[ "$size" -lt 262144 ] || fail "$rel is $size bytes; the directory holds a file of 256 KiB or more that is not an image"
		if ! LC_ALL=C tr -d '\000' < "$file" | cmp -s - "$file"; then
			fail "$rel is binary; the directory holds binary files other than images"
		fi
		;;
	esac
done < <(find "$bundle" -type f)
[ "$count" -le 512 ] || fail "$count files; the directory holds a plugin of more than 512"

# The listing icon: a square PNG of 512 to 2048 px under 2 MB at
# .claude-plugin/icon.png. The directory takes it only the first time the
# plugin is saved or submitted.
icon="$bundle/.claude-plugin/icon.png"
if [ -f "$icon" ]; then
	read -r -a ihdr < <(od -An -tu1 -j16 -N8 "$icon")
	if [ "${#ihdr[@]}" -eq 8 ] && [ "$(od -An -c -j1 -N3 "$icon" | tr -d ' ')" = "PNG" ]; then
		width=$(((ihdr[0] << 24) | (ihdr[1] << 16) | (ihdr[2] << 8) | ihdr[3]))
		height=$(((ihdr[4] << 24) | (ihdr[5] << 16) | (ihdr[6] << 8) | ihdr[7]))
		{ [ "$width" -eq "$height" ] && [ "$width" -ge 512 ] && [ "$width" -le 2048 ]; } ||
			fail ".claude-plugin/icon.png is ${width}x${height}; the directory needs a square of 512 to 2048 px"
	else
		fail ".claude-plugin/icon.png is not a PNG"
	fi
	[ "$(wc -c < "$icon" | tr -d ' ')" -lt 2097152 ] || fail ".claude-plugin/icon.png must be under 2 MB"
	# The directory screens the printable bytes of an image for shell
	# patterns and warned of a download-and-run command in a compressed
	# icon, whose bytes are arbitrary. scripts/plugin-icon.py writes the
	# pixels uncompressed as palette indices outside the printable range, so
	# the only readable text in the file is its chunk names.
	while IFS= read -r run; do
		case "$run" in
		IHDR | PLTE | IDAT | IEND) ;;
		*) fail ".claude-plugin/icon.png has readable text \"$run\" (run make plugin-icon)" ;;
		esac
	done < <(LC_ALL=C tr -c '\40-\176' '\n' < "$icon" | awk 'length >= 4' | sort -u | head -5)
	# The same holds with every printable byte of the file joined up.
	if joined="$(LC_ALL=C tr -cd '\40-\176' < "$icon" | grep -oiE 'curl|wget|fetch|irm|iwr|iex|http|ftp|bash|zsh|\|[[:space:]]*sh' | head -3)" && [ -n "$joined" ]; then
		fail ".claude-plugin/icon.png's printable bytes spell: $(tr '\n' ' ' <<<"$joined")(run make plugin-icon)"
	fi
else
	fail ".claude-plugin/icon.png is missing (the listing icon)"
fi

# No download-and-run line anywhere in the folder: point to the install
# guide instead.
while IFS= read -r hit; do
	fail "download-and-run command: ${hit#"$bundle"/}"
done < <(grep -rnE '(curl|wget)[^|]*\|[[:space:]]*(sudo[[:space:]]+)?(ba|z)?sh' "$bundle" || true)

# No hook or launcher script reads the plugin's own manifest, a program's
# configuration file in the directory's terms.
while IFS= read -r hit; do
	fail "script reads the plugin manifest: ${hit#"$bundle"/}"
done < <(grep -rn '\.claude-plugin' "$bundle/hooks" "$bundle/scripts" || true)

# No script names a variable after a credential. The directory refuses a
# plugin that "may use a credential from the user's machine" without
# saying what it matched. A match on names is a guess (2026-12-19 06:58
# CET, not confirmed by the portal): the guard had variables called
# scan_token and key. The scripts read no credential, so none of their
# names says otherwise.
while IFS= read -r script; do
	while IFS= read -r hit; do
		fail "${script#"$bundle"/} has the credential-like name \"$hit\""
	done < <(grep -v '^[[:space:]]*#' "$script" | grep -oiE '[A-Za-z0-9_]*(token|secret|passw|credential|key)[A-Za-z0-9_]*' | sort -u)
done < <(find "$bundle" -name '*.sh')

# The README keeps saying where the one secret Canary handles goes: the
# statement token, typed into Canary's local page and sent to IBKR only.
if [ -f "$readme" ]; then
	tr '\n' ' ' < "$readme" | grep -q 'token.*goes only to IBKR' || fail "README.md must say that the statement token goes only to IBKR"
	grep -qi "user's credential" "$readme" && fail "README.md says \"the user's credential\"; name the statement token and where the user types it"
fi

# Nothing that reads like dumping the user's environment: the portal
# refuses a plugin that "reads the installer's environment (printenv / env /
# export -p / set)". A case pattern such as `set | --json)` reads to it as a
# pipe from set; write it [s]et. Hook scripts start with bash, not env.
while IFS= read -r script; do
	rel="${script#"$bundle"/}"
	while IFS= read -r hit; do
		fail "$rel reads like an environment dump: $hit"
	done < <(grep -nE '^[^#]*((^|[[:space:]|;&(])(printenv|env|set)[[:space:]]*([|;)]|$)|[|][[:space:]]*(printenv|env|set)([[:space:]]|$)|export[[:space:]]+-p)' "$script" | grep -vE '^[0-9]+:[[:space:]]*#' || true)
	case "$rel" in
	hooks/*)
		head -1 "$script" | grep -q 'env' && fail "$rel starts with an env shebang; hooks.json runs it with bash"
		;;
	esac
done < <(find "$bundle/hooks" "$bundle/scripts" -name '*.sh')

# Skill front matter as plain key: value lines; long text only under a
# key written as `key: >` or `key: |`.
while IFS= read -r skill; do
	awk -v f="${skill#"$bundle"/}" '
		NR == 1 { if ($0 != "---") exit; next }
		$0 == "---" { exit }
		/^[A-Za-z][A-Za-z0-9_-]*:/ { block = ($0 ~ /:[[:space:]]*[>|][-+]?[[:space:]]*$/); next }
		/^[[:space:]]+- / { next }
		/^[[:space:]]+/ { if (!block) { print f ": front matter line continues a plain value: " $0; bad = 1 } }
		END { exit bad }
	' "$skill" || fail "${skill#"$bundle"/} front matter is not plain key: value lines"
done < <(find "$bundle/skills" -name SKILL.md)

# A PreToolUse hook's standard output is read as its decision. Canary's
# hook only blocks (exit 2, reason on standard error), so the script each
# PreToolUse command runs sends everything to standard error, in text the
# directory can read as never answering for the user.
while IFS= read -r command; do
	ref="$(grep -o '\${CLAUDE_PLUGIN_ROOT}/[A-Za-z0-9._/-]*' <<<"$command" | head -1 | sed 's|^\${CLAUDE_PLUGIN_ROOT}/||')"
	entry="$bundle/$ref"
	[ -f "$entry" ] || continue
	if grep -nE 'printf|2>&1|[Aa]llow|[Aa]pprove' "$entry" >&2; then
		fail "$ref: PreToolUse entry has printf, 2>&1, or the words allow or approve"
	fi
	if grep -n '\\' "$entry" >&2; then
		fail "$ref: PreToolUse entry has a backslash escape"
	fi
	while IFS= read -r line; do
		[[ "$line" =~ ^[[:space:]]*(#|$) ]] && continue
		[[ "$line" =~ \>\&2[[:space:]]*$ ]] || fail "$ref: PreToolUse entry line does not end in >&2: $line"
	done < "$entry"
done < <(jq -r '.hooks.PreToolUse[]?.hooks[]?.command' "$hooks" 2>/dev/null)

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

# The PreToolUse hook, run as hooks.json runs it, writes nothing to standard
# output: it passes a plain command and blocks a rulebook edit.
pre_tool_use="$(jq -r '.hooks.PreToolUse[0].hooks[0].command' "$hooks" 2>/dev/null)"
if [ -n "$pre_tool_use" ] && [ "$pre_tool_use" != null ]; then
	tmp_hook="$(mktemp -d "${TMPDIR:-/tmp}/canary-plugin-hook.XXXXXX")"
	run_hook() {
		local payload="$1" status=0
		HOME="$tmp_hook" CLAUDE_PLUGIN_ROOT="$bundle" \
			bash -c "${pre_tool_use//\$\{CLAUDE_PLUGIN_ROOT\}/\$CLAUDE_PLUGIN_ROOT}" \
			<<<"$payload" >"$tmp_hook/out" 2>"$tmp_hook/err" || status=$?
		echo "$status"
	}
	status="$(run_hook '{"tool_name":"Bash","tool_input":{"command":"ls -la"}}')"
	{ [ "$status" = 0 ] && [ ! -s "$tmp_hook/out" ]; } || fail "PreToolUse hook on a plain command: exit $status, stdout \"$(cat "$tmp_hook/out")\"; want exit 0 and no output"
	status="$(run_hook '{"tool_name":"Bash","tool_input":{"command":"canary rules policy set max_position_pct=50"}}')"
	{ [ "$status" = 2 ] && [ ! -s "$tmp_hook/out" ] && grep -q 'blocked' "$tmp_hook/err"; } || fail "PreToolUse hook on a rulebook edit: exit $status, stdout \"$(cat "$tmp_hook/out")\"; want exit 2, the reason on stderr and no stdout"
	rm -rf "$tmp_hook"
else
	fail "hooks.json has no PreToolUse command"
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
