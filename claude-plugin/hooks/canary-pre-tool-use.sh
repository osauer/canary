#!/bin/bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fail-closed shim for the compiled Canary PreToolUse safety hook
# (`canary internal-hook pre-tool-use`). Commands that cannot spell or expand
# to `canary` or `ibkr` exit 0 immediately without spawning a subprocess.

set -euo pipefail
LC_ALL=C

payload="$(cat)"

trap 'status=$?; if [[ "$status" -ne 0 && "$status" -ne 2 ]]; then printf "Canary CLI safety hook blocked command: hook failed (status %s) and refused the command.\n" "$status" >&2; exit 2; fi' EXIT

if [[ -z "$payload" ]]; then
  exit 0
fi

# The host names the working directory and the transcript file beside the tool
# input. Neither runs anything, so a directory named after the product must not
# count as a mention of the CLI. Take the payload's leading plain members one
# by one and leave out those two; the first object, array or escaped string
# (the tool input at the latest) ends the walk, and everything from there on is
# judged as it stands.
member_re='^[[:space:]]*"([^"\]*)"[[:space:]]*:[[:space:]]*("[^"\]*"|[-+.0-9A-Za-z]+)[[:space:]]*,'
judged="$payload"
if [[ "$payload" =~ ^[[:space:]]*\{ ]]; then
  judged=''
  rest="${payload:${#BASH_REMATCH[0]}}"
  while [[ "$rest" =~ $member_re ]]; do
    rest="${rest:${#BASH_REMATCH[0]}}"
    case "${BASH_REMATCH[1]}" in
      cwd | transcript_path) ;;
      *) judged+="${BASH_REMATCH[0]}" ;;
    esac
  done
  judged+="$rest"
fi

# Fast path: if what is left cannot spell or glob-expand to `canary` or
# `ibkr` (including JSON-escaped newlines `\n` or `\uXXXX`) and contains no
# ANSI-C `$'` string, no Canary command can run.
g='([][\\"'\''*{},'$'\n'']|\\[nrt])*'
reach_re=''
for cli_name in canary ibkr; do
  part=''
  for ((li = 0; li < ${#cli_name}; li++)); do
    if [[ -n "$part" ]]; then
      part+="$g"
    fi
    part+="(${cli_name:$li:1}"'|[?]|\[[^]]*])'
  done
  reach_re+="${reach_re:+|}$part"
done
if [[ ! "$judged" =~ $reach_re && "$judged" != *"\$'"* && "$judged" != *'\u'* ]]; then
  exit 0
fi

# Locate the compiled hook engine binary. Test suites may pin CANARY_HOOK_BIN
# so PATH stubs can intercept only the `canary trading status --json` call.
engine=''
for cand in \
  "${CANARY_HOOK_BIN:-}" \
  "${CLAUDE_PROJECT_DIR:+$CLAUDE_PROJECT_DIR/bin/canary}" \
  "$(command -v canary 2>/dev/null || true)" \
  "$HOME/.local/bin/canary" \
  /opt/homebrew/bin/canary \
  /usr/local/bin/canary; do
  if [[ -n "$cand" && -x "$cand" ]]; then
    engine="$cand"
    break
  fi
done

if [[ -z "$engine" ]]; then
  printf 'Canary CLI safety hook blocked command: canary executable not found; install Canary before running Canary CLI commands.\n' >&2
  exit 2
fi

rc=0
err_out="$(printf '%s' "$payload" | "$engine" internal-hook pre-tool-use 2>&1 >/dev/null)" || rc=$?
if [[ "$rc" -eq 0 ]]; then
  exit 0
fi
if [[ "$rc" -eq 2 && "$err_out" == *"Canary CLI safety hook blocked command:"* ]]; then
  printf '%s\n' "$err_out" >&2
  exit 2
fi
printf 'Canary CLI safety hook blocked command: update canary (canary update) so the CLI safety hook matches this plugin (status %s).\n' "$rc" >&2
exit 2
