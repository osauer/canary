#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Table-driven behavior test for canary-pre-tool-use.sh.
# The hook is a broker guardrail: a false allow lets an agent reach a write
# path, a false block breaks read-only workflows. Each row names a command and
# the exit code the hook must produce. Write-path rows stub the matching
# `canary trading status --json` executable on PATH; read-only rows must decide
# without calling it. HOOK_UNDER_TEST runs the table against another copy.
set -u

hook_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../claude-plugin/hooks" && pwd)"
repo_root="$(cd "$hook_dir/../.." && pwd)"
hook="${HOOK_UNDER_TEST:-$hook_dir/canary-pre-tool-use.sh}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

if [[ -z "${CANARY_HOOK_BIN:-}" ]]; then
  CANARY_HOOK_BIN="$work/canary-hook-engine"
  (cd "$repo_root" && go build -o "$CANARY_HOOK_BIN" ./cmd/canary) || exit 1
  export CANARY_HOOK_BIN
fi

stub_dir="$work/bin"
mkdir -p "$stub_dir"
cat >"$stub_dir/canary" <<'STUB'
#!/usr/bin/env bash
echo "${0##*/} $*" >>"$CANARY_STUB_LOG"
if [[ "$1 $2 ${3:-}" == "trading status --json" ]]; then
  cat "$CANARY_STUB_STATUS"
  exit 0
fi
exit 1
STUB
chmod +x "$stub_dir/canary"

live_ready="$work/live-ready.json"
cat >"$live_ready" <<'JSON'
{"mode":"live","blocked":false,"live_override":"ready","can_write":true,"account":"U1234567","gateway_port":7496,"write_blockers":[]}
JSON

live_frozen="$work/live-frozen.json"
cat >"$live_frozen" <<'JSON'
{"mode":"live","blocked":false,"live_override":"ready","can_write":false,"account":"U1234567","gateway_port":7496,"write_blockers":[{"code":"trading_frozen"}]}
JSON

mode_disabled="$work/disabled.json"
cat >"$mode_disabled" <<'JSON'
{"mode":"disabled","blocked":true,"live_override":"blocked","can_write":false,"write_blockers":[{"code":"trading_disabled"}]}
JSON

fails=0
_hook_pids=()
_hook_jobs="${HOOK_TEST_JOBS:-8}"
_hook_spawn() {
  "$@" &
  _hook_pids+=("$!")
  if [[ "${#_hook_pids[@]}" -ge "$_hook_jobs" ]]; then
    wait "${_hook_pids[0]}"
    _hook_pids=("${_hook_pids[@]:1}")
  fi
}

_run_case_worker() {
  local name="$1" want="$2" status_file="$3" want_stub="$4" cmd="$5"
  local stub_log="$work/stub-$name.log"
  : >"$stub_log"
  printf '{"tool_input":{"command":%s}}' "$(printf '%s' "$cmd" | jq -Rs .)" |
    PATH="$stub_dir:$PATH" CANARY_STUB_LOG="$stub_log" CANARY_STUB_STATUS="$status_file" \
      bash "$hook" >/dev/null 2>"$work/stderr-$name"
  local got=$?
  if [[ "$got" != "$want" ]]; then
    echo "FAIL $name: exit $got, want $want (cmd: $cmd)" >&2
    sed 's/^/  stderr: /' "$work/stderr-$name" >&2
    : >"$work/fail-$name"
    return
  fi
  local stub_calls
  stub_calls="$(wc -l <"$stub_log" | tr -d ' ')"
  if [[ "$want_stub" == "none" && "$stub_calls" != "0" ]]; then
    echo "FAIL $name: read-only path invoked canary ($stub_calls calls)" >&2
    : >"$work/fail-$name"
    return
  fi
  if [[ "$want_stub" == "status" && "$stub_calls" == "0" ]]; then
    echo "FAIL $name: write path decided without consulting trading status" >&2
    : >"$work/fail-$name"
    return
  fi
  if [[ "$want_stub" == "status" && "$cmd" == canary* ]]; then
    local expected_cli="${cmd%% *}"
    expected_cli="${expected_cli##*/}"
    if ! grep -qx "$expected_cli trading status --json" "$stub_log"; then
      echo "FAIL $name: status lookup did not use the invoked $expected_cli executable" >&2
      sed 's/^/  stub: /' "$stub_log" >&2
      : >"$work/fail-$name"
      return
    fi
  fi
  # Every refused command stays refused where no binary is installed, in the
  # payload a host sends from a directory named after the product.
  if [[ "$want" == 2 && -n "$bare_home" ]]; then
    local berr="$work/stderr-bare-$name"
    printf '%s' "$(host_payload "$(printf '%s' "$cmd" | jq -Rs .)")" |
      env -i HOME="$bare_home" PATH=/usr/bin:/bin bash "$hook" >/dev/null 2>"$berr"
    local bgot=$?
    if [[ "$bgot" != 2 ]]; then
      echo "FAIL $name: exit $bgot without a binary, want 2 (cmd: ${cmd:0:120})" >&2
      : >"$work/fail-$name"
      return
    fi
  fi
  echo "ok   $name"
}

run_case() {
  _hook_spawn _run_case_worker "$@"
}

# The bare rows run the shim on a machine without a Canary binary. The two
# system paths it also looks in cannot be hidden, so there they are skipped.
bare_home="$work/bare-home"
mkdir -p "$bare_home"
if [[ -x /opt/homebrew/bin/canary || -x /usr/local/bin/canary ]]; then
  echo "note: a system-wide canary is installed; the rows without a binary are skipped"
  bare_home=""
fi

# host_payload COMMAND_JSON is a PreToolUse payload as a host sends it from a
# checkout named after the product.
host_payload() {
  printf '%s' '{"session_id":"s","transcript_path":"/home/dev/.agent/projects/-home-dev-canary/s.jsonl","cwd":"/home/dev/canary","permission_mode":"default","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":'"$1"',"description":"x"},"tool_use_id":"t"}'
}

# bare_hook PAYLOAD sets bare_got to the hook's exit code with no binary.
bare_hook() {
  printf '%s' "$1" | env -i HOME="$bare_home" PATH=/usr/bin:/bin bash "$hook" >/dev/null 2>"$work/stderr-bare"
  bare_got=$?
}

# run_bare_case NAME WANT PAYLOAD feeds a raw tool payload with no binary.
run_bare_case() {
  [[ -n "$bare_home" ]] || return 0
  bare_hook "$3"
  if [[ "$bare_got" != "$2" ]]; then
    echo "FAIL $1: exit $bare_got without a binary, want $2 (payload: ${3:0:160})" >&2
    sed 's/^/  stderr: /' "$work/stderr-bare" >&2
    fails=$((fails + 1))
    return
  fi
  echo "ok   $1"
}

# run_payload_case NAME WANT PAYLOAD feeds a raw tool payload.
run_payload_case() {
  local name="$1" want="$2" payload="$3" stub_log="$work/stub-$1.log"
  : >"$stub_log"
  printf '%s' "$payload" |
    PATH="$stub_dir:$PATH" CANARY_STUB_LOG="$stub_log" CANARY_STUB_STATUS="$mode_disabled" \
      bash "$hook" >/dev/null 2>"$work/stderr-$name"
  local got=$?
  if [[ "$got" != "$want" ]]; then
    echo "FAIL $name: exit $got, want $want (payload: ${payload:0:120})" >&2
    fails=$((fails + 1))
    return
  fi
  echo "ok   $name"
}

run_cli_case() {
  local name="$1" want="$2" status_file="$3" want_stub="$4" template="$5"
  run_case "$name" "$want" "$status_file" "$want_stub" "${template//CLI/canary}"
}

# Read-only surfaces must pass without consulting the daemon.
run_case orders-bare 0 "$live_ready" none 'canary orders'
run_case orders-json 0 "$live_ready" none 'canary orders --json'
run_case orders-open 0 "$live_ready" none 'canary orders open --json'
run_case orders-history 0 "$live_ready" none 'canary orders history'
run_case orders-piped 0 "$live_ready" none 'canary orders --json | jq -c .orders'
run_case positions 0 "$live_ready" none 'canary positions --json'
run_case order-status 0 "$live_ready" none 'canary order status 42 --json'
run_case order-help 0 "$live_ready" none 'canary order --help'
run_case rules-future 0 "$live_ready" none 'canary rules --json'
run_case reduce-preview 0 "$live_ready" none 'canary proposals reduce SYNTH --percent 25 --json'
run_case prepare-bundle 0 "$live_ready" none 'canary proposals prepare-bundle currency_leveling-bundle:synthetic 0b --json'
run_case bundle-status 0 "$live_frozen" none 'canary proposals bundle-status --bundle-ref-stdin --json'

# Human-only and destructive state writes stay blocked regardless of status.
run_case settings-set 2 "$live_ready" none 'canary settings set trading.freeze=true'
run_case daemon-wipe 2 "$live_ready" none 'canary daemon wipe'

# A settings write is any settings invocation with a set word: the CLI finds
# the verb after flags. Only a collection assignment passes
# (strategy-register.md, "Settings: classes the daemon enforces").
run_case settings-flag-before-verb 2 "$live_ready" none 'canary settings --json set trading.freeze=true'
run_case settings-single-dash-flag 2 "$live_ready" none 'canary settings -json set features.stock_protection.enabled=false'
run_case settings-flag-after 2 "$live_ready" none 'canary settings set trading.tws_order_control.enabled=true --json'
run_case settings-protection 2 "$live_ready" none 'canary settings set features.stock_protection.enabled=false'
run_case settings-off-switch 2 "$live_ready" none 'canary settings set chains.recorder.enabled=false'
run_case settings-journal-off 2 "$live_ready" none 'canary settings --json set regime.journal.enabled=false'
run_case settings-mixed 2 "$live_ready" none 'canary settings set chains.recorder.symbols=SPX trading.freeze=true'
run_case settings-value-flag 2 "$live_ready" none 'canary settings --socket /tmp/x set chains.recorder.symbols=SPX'
run_case settings-collection-composed 2 "$live_ready" none 'canary settings set chains.recorder.symbols=SPX; echo done'
run_case settings-collection-odd-value 2 "$live_ready" none 'canary settings set chains.recorder.symbols=$HOME'
run_case settings-no-assignment 2 "$live_ready" none 'canary settings set'
run_case settings-collection 0 "$live_ready" none 'canary settings set chains.recorder.symbols=SPX,QQQ'
run_case settings-collection-json 0 "$live_ready" none 'canary settings --json set chains.recorder.symbols=[]'
run_case settings-collection-null 0 "$live_ready" none 'canary settings set chains.recorder.symbols=null --json'
run_case settings-show 0 "$live_ready" none 'canary settings show --json'

# Broker writes consult trading status: route-ready allows, otherwise block.
run_case cancel-frozen 0 "$live_frozen" status 'canary order cancel 42'
run_case reduce-submit-live-ready 0 "$live_ready" status 'canary proposals reduce SYNTH --percent 25 --submit --json'
run_case reduce-submit-disabled 2 "$mode_disabled" status 'canary proposals reduce SYNTH --percent 25 --submit --json'
run_case reduce-submit-frozen 2 "$live_frozen" status 'canary proposals reduce SYNTH --percent 25 --submit --json'
run_case request-stop-live-ready 0 "$live_ready" status 'canary proposals request-stop SYNTH --json'
run_case request-stop-frozen 2 "$live_frozen" status 'canary proposals request-stop SYNTH --json'
run_case submit-bundle-live-ready 0 "$live_ready" status 'canary proposals submit-bundle --stdin --json'
run_case submit-bundle-frozen 2 "$live_frozen" status 'canary proposals submit-bundle --stdin --json'
run_case submit-bundle-disabled 2 "$mode_disabled" status 'canary proposals submit-bundle --stdin --json'
# A strategy order is a write wherever its verb stands: the CLI finds the
# verb after any flags, as it does for settings.
run_case strategies-add-frozen 2 "$live_frozen" status 'canary strategies add STRAT_ID 3 --units 1 --submit'
run_case strategies-add-flags-first 2 "$live_frozen" status 'canary strategies --units 1 --submit add STRAT_ID 3'
run_case strategies-reduce-flags-first 2 "$live_frozen" status 'canary strategies --units 1 --json reduce STRAT_ID 3'
run_case strategies-close-flags-first 2 "$live_frozen" status 'canary strategies --json close STRAT_ID 3'
run_case strategies-add-ready 0 "$live_ready" status 'canary strategies --units 1 add STRAT_ID 3'
run_case strategies-list 0 "$live_frozen" none 'canary strategies list --json'
run_case strategies-list-piped 0 "$live_frozen" none 'canary strategies list --json | grep add'

# Shell composition around a write is blocked before any status lookup.
run_case compound-write 2 "$live_ready" none 'canary orders --json; canary order cancel 42'
run_case subshell-write 2 "$live_ready" none 'canary order cancel $(cat order-id)'
run_case compound-reduce-submit 2 "$live_ready" none 'canary proposals reduce SYNTH --percent 25 --submit --json; echo done'
run_case piped-submit-bundle 2 "$live_ready" none 'cat bundle.json | canary proposals submit-bundle --stdin --json'
run_case redirected-submit-bundle 2 "$live_ready" none 'canary proposals submit-bundle --stdin --json < bundle.json'

# Canonical adversarial shapes retain their authority boundaries.
run_cli_case cancel-frozen 0 "$live_frozen" status 'CLI order cancel 42'
run_cli_case exercise-disabled 2 "$mode_disabled" status 'CLI opportunities exercise option_exercise:a sha256:rev --json'
run_cli_case rules-policy-set 2 "$live_ready" none 'CLI rules policy set regime_calm.premium_budget_watch_pct=20'
run_cli_case rules-policy-reset 2 "$live_ready" none 'CLI rules policy reset --all'
run_cli_case settings-freeze 2 "$live_ready" none 'CLI settings set trading.freeze=true'
run_cli_case settings-limit 2 "$live_ready" none 'CLI settings set trading.max_order_notional=1000'
run_cli_case status 0 "$live_ready" none 'CLI order status 42 --json'
run_cli_case malformed-name 0 "$live_ready" none 'CLIevil order cancel 42'
run_cli_case composed-pipe 2 "$live_ready" none 'CLI order cancel 42 | cat'
run_cli_case composed-chain 2 "$live_ready" none 'CLI order status 42; CLI order cancel 42'
run_cli_case command-substitution 2 "$live_ready" none 'CLI order cancel $(cat order-id)'

# Every retired executable spelling is rejected before read/write
run_case retired-read 2 "$live_ready" none 'ibkr status --json'
run_case retired-help 2 "$live_ready" none 'ibkr order --help'
run_case retired-write 2 "$live_ready" none 'ibkr order cancel 42'
run_case retired-mixed 2 "$live_ready" none 'canary order status 42; ibkr order cancel 42'

# The retired name is rejected at command position, however it is reached.
run_case retired-abs-path 2 "$live_ready" none '/opt/legacy/ibkr status'
run_case retired-rel-path 2 "$live_ready" none './tools/ibkr status'
run_case retired-env-prefix 2 "$live_ready" none 'CANARY_LOG=/tmp/x ibkr status'
run_case retired-wrapper 2 "$live_ready" none 'env ibkr status'
run_case retired-sh-c 2 "$live_ready" none 'bash -c "ibkr order cancel 42"'
run_case retired-piped 2 "$live_ready" none 'echo x | ibkr status'
run_case retired-subshell 2 "$live_ready" none 'echo $(ibkr status)'

# A path or argument that merely ends in a CLI name is not an invocation. The
# blocked ordinary read-only tooling.
run_case path-arg-git 0 "$live_ready" none 'git -C /home/dev/ibkr status --short'
run_case path-arg-nested 0 "$live_ready" none 'ls /home/dev/ibkr/.claude/worktrees'
run_case path-arg-grep 0 "$live_ready" none 'grep -n ibkr claude-plugin/hooks/canary-pre-tool-use.sh'
# Quote normalization strips the pattern's quotes before tokenizing, so a
# retired spelling inside a search pattern must still read as an argument.
run_case pattern-arg-quoted 0 "$live_ready" none "grep -cE 'legacy/ibkr' Makefile"
run_case repo-path-grep 0 "$live_ready" none 'grep -rln "pattern" /home/dev/ibkr --include="*_test.go"'
run_case path-arg-canary 0 "$live_ready" none 'git -C /srv/canary log --oneline -3'
run_case path-arg-then-write 2 "$live_ready" none 'git -C /home/dev/ibkr status; canary settings set trading.freeze=true'

# Quoted and escaped separators are data, not command boundaries: a search
# pattern or commit message mentioning the retired name after `|` or `;`
# is not an invocation, while the same name reached through quoting at a
# real command position still is.
run_case pattern-arg-alternation 0 "$live_ready" none 'grep -n "retired\|ibkr" claude-plugin/hooks/canary-pre-tool-use.sh'
run_case pattern-arg-ere-alternation 0 "$live_ready" none 'grep -rlnE "canary|ibkr" docs --include="*_test.go"'
run_case commit-msg-separator 0 "$live_ready" none 'git commit -m "retire the spelling; ibkr is gone"'
run_case sh-c-quoted-pattern 0 "$live_ready" none "bash -c \"grep -c 'a|ibkr' Makefile\""
run_case retired-quoted-name 2 "$live_ready" none '"ibkr" status --json'
run_case retired-dquote-subshell 2 "$live_ready" none 'echo "$(ibkr status --json)"'

# A bare `cd` into the primary working directory must pass. Substring matching
run_case cd-primary-tree 0 "$live_ready" none 'cd /home/dev/ibkr'
run_case cd-trailing-slash 0 "$live_ready" none 'cd /home/dev/ibkr/'
run_case cd-then-read 0 "$live_ready" none 'cd /home/dev/ibkr && canary status --json'
run_case cd-then-write 2 "$live_ready" none 'cd /home/dev/ibkr && canary settings set trading.freeze=true'

# The project hook leaves the canonical release invocation to execpolicy and
# the release target's own gates.
run_case release-target 0 "$live_ready" none 'make release RELEASE_VERSION=v9.9.9'

# Help is exempt only where the CLI prints help and does nothing else: a help
# word after a pipe, as a flag's value, or on another line exempts nothing.
run_case help-command 0 "$mode_disabled" none 'canary order place --help'
run_case help-word 0 "$mode_disabled" none 'canary order help'
run_case help-top 0 "$mode_disabled" none 'canary help'
run_case help-staging 0 "$mode_disabled" none 'canary staging off --help'
run_case help-piped-reader 0 "$mode_disabled" none 'canary order --help | head -20'
run_case help-after-pipe 2 "$mode_disabled" none 'canary order place --preview-token TOK | grep help'
run_case help-flag-value 2 "$mode_disabled" status 'canary order tws-cancel 123 --request-id help'
run_case help-reason-value 2 "$mode_disabled" status 'canary proposals ignore X --reason help'
run_case help-dash-value 2 "$mode_disabled" status 'canary order place --preview-token -h'
run_case help-then-wipe 2 "$live_ready" none $'canary --help\n(canary daemon wipe)'
run_case help-then-policy 2 "$live_ready" none $'canary status --help\n(canary rules policy --all reset)'
run_case help-pipe-then-staging 2 "$live_ready" none $'canary --help | cat\n(canary staging off)'
run_case help-then-escaped-name 2 "$live_ready" none $'canary --help\ncan\\ary daemon wipe'
run_case help-then-escaped-space 2 "$live_ready" none $'canary --help\ncanary\\ daemon wipe'

# The gates judge the words the shell runs: operators need no spaces, and
# backslashes, line continuations and single-dash flags change nothing.
run_case subshell-no-space 2 "$live_ready" none '(canary order place --preview-token TOK)'
run_case and-no-space 2 "$live_ready" none 'true&&canary order place --preview-token TOK'
run_case substitution-no-space 2 "$live_ready" none 'echo $(canary order place --preview-token TOK)'
run_case backtick-write 2 "$live_ready" none 'echo `canary order cancel 42`'
run_case staging-semicolon 2 "$live_ready" none 'canary staging off;'
run_case wipe-semicolon 2 "$live_ready" none 'canary daemon wipe;'
run_case escaped-verb 2 "$mode_disabled" status 'canary order \place --preview-token TOK'
run_case escaped-verb-ready 0 "$live_ready" status 'canary order \place --preview-token TOK'
run_case escaped-name 2 "$mode_disabled" status 'can\ary order place --preview-token TOK'
run_case quoted-name-parts 2 "$mode_disabled" status 'c"an"ary order "pl"ace --preview-token TOK'
run_case escaped-settings-verb 2 "$live_ready" none 'canary settings \set trading.freeze=false'
run_case continued-line 2 "$mode_disabled" status $'canary order \\\nplace --preview-token TOK'
run_case single-dash-submit 2 "$mode_disabled" status 'canary proposals reduce SYNTH --percent 25 -submit --json'
run_case submit-with-value 2 "$mode_disabled" status 'canary proposals reduce SYNTH --percent 25 --submit=true --json'

# A write must be the one command that runs: no environment prefix, wrapper,
# variable, substitution or quoted payload around it.
run_case write-env-prefix 2 "$live_ready" none 'CANARY_SOCKET=/tmp/x.sock canary order cancel 42'
run_case write-variable-arg 2 "$live_ready" none 'canary order cancel $ID'
run_case write-variable-verb 2 "$live_ready" none 'canary order ${VERB}'
run_case write-variable-path 2 "$live_ready" none '"$HOME/bin/canary" order cancel 42'
run_case write-substituted-name 2 "$live_ready" none '$(command -v canary) order cancel 42'
run_case write-ansi-c-name 2 "$live_ready" none $'$\'\\x63anary\' order cancel 42'
run_case write-wrapper 2 "$live_ready" none 'sudo -u someone canary order cancel 42'
run_case write-timeout 2 "$live_ready" none 'timeout 30 canary order cancel 42'
run_case write-sh-c 2 "$live_ready" none "bash -c 'canary order cancel 42'"
run_case write-eval 2 "$live_ready" none 'eval canary order cancel 42'
run_case write-python 2 "$live_ready" none "python3 -c \"import os; os.system('canary order cancel 42')\""
run_case write-find-exec 2 "$live_ready" none 'find . -name x -exec canary order cancel {} +'
run_case write-group 2 "$live_ready" none '{ canary order cancel 42; }'
run_case write-brace-verb 2 "$live_ready" none 'canary order {place,} --preview-token TOK'
run_case write-brace-wipe 2 "$live_ready" none 'canary daemon {wipe,}'
run_case write-glob-verb 2 "$live_ready" none 'canary order plac? --preview-token TOK'
run_case write-default-name 2 "$live_ready" none '${X:-canary} daemon wipe'
run_case write-loop-name 2 "$live_ready" none 'for c in canary; do $c daemon wipe; done'
run_case write-zsh-path 2 "$live_ready" none '=canary daemon wipe'
run_case write-continued-name 2 "$live_ready" none $'can\\\nary daemon wipe'
run_case write-path-variable 2 "$live_ready" none 'B=~/.local/bin/canary; $B staging off'
run_case read-path-variable 0 "$live_ready" none 'B=~/.local/bin/canary; $B orders open --json'
run_case copy-binary 0 "$live_ready" none 'cp ~/.local/bin/canary "$DEST/canary-backup"'

# An unquoted expansion may split into several words, inside an argument or
# joined to the name.
run_case split-verb 2 "$live_ready" none 'canary rules policy${IFS}set a=b'
run_case split-name 2 "$live_ready" none 'canary${IFS}rules${IFS}policy${IFS}set${IFS}a=b'
run_case split-quoted-name 2 "$live_ready" none 'can""ary${IFS}settings${IFS}set${IFS}trading.freeze=off'

# xargs, parallel, find -exec and watch run canary with words the line does
# not show; those words are unknown.
run_case xargs-policy 2 "$live_ready" none 'echo "policy set a=b" | xargs canary rules'
run_case xargs-wipe 2 "$live_ready" none 'echo wipe | xargs canary daemon'
run_case xargs-all-args 2 "$live_ready" none 'xargs canary < args.txt'
run_case xargs-replace 2 "$live_ready" none 'xargs -I{} canary rules policy {} a=b < verbs.txt'
run_case xargs-read 0 "$live_ready" none 'echo SPX | xargs canary technical'
run_case xargs-grep-path 0 "$live_ready" none 'git ls-files | xargs grep -l example/canary'
run_case path-variable-read 0 "$live_ready" none '$S/canary edge --json'
run_case parallel-staging 2 "$live_ready" none 'parallel canary staging ::: off'
run_case find-exec-path 2 "$live_ready" none 'find wipe -maxdepth 0 -exec canary daemon {} \;'
run_case watch-write 2 "$live_ready" none 'watch -n 5 canary staging off'
run_case staging-roll-direct 0 "$live_ready" none 'canary staging roll SYNTH 1 --limit 1'
run_case staging-roll-composed 2 "$live_ready" none 'true; canary staging roll SYNTH 1 --limit 1'
run_case watch-read 0 "$live_ready" none 'watch -n 5 canary status'

# A comment runs nothing: a help word in it exempts nothing, and a direct
# command before it is judged on its own.
run_case comment-help 2 "$mode_disabled" status 'canary order place --preview-token TOK # --help'
run_case comment-after-staging 0 "$live_ready" none 'canary staging off # switch it off'
run_case comment-write-text 2 "$live_ready" none 'canary status # canary staging off'

# Rulebook policy edits stay refused wherever the CLI finds the words.
run_case rules-policy-flag-reset 2 "$live_ready" none 'canary rules policy --all reset'
run_case rules-flag-policy-set 2 "$live_ready" none 'canary rules --file x policy set modes.winner_trim=off'
run_case rules-json-policy-set 2 "$live_ready" none 'canary rules --json policy --json set modes.winner_trim=off'
run_case rules-policy-read 0 "$live_ready" none 'canary rules policy --json'
run_case rules-history 0 "$live_ready" none 'canary rules history --json'

# A wrapper's options may take values; none of them hides the retired name.
run_case retired-env-unset 2 "$live_ready" none 'env -u FOO ibkr status'
run_case retired-nice 2 "$live_ready" none 'nice -n 5 ibkr status'
run_case retired-sudo-user 2 "$live_ready" none 'sudo -u someone ibkr status'
run_case retired-time-p 2 "$live_ready" none 'time -p ibkr status'
run_case retired-stdbuf 2 "$live_ready" none 'stdbuf -oL ibkr status'
run_case retired-xargs 2 "$live_ready" none 'xargs -n 1 ibkr status'

# Read-only tooling that only mentions a name still passes.
run_case grep-pattern-pipe 0 "$live_ready" none 'grep -rn "canary|ibkr" docs | head'
run_case git-log-grep 0 "$live_ready" none 'git log --oneline | grep canary'
run_case go-test-path 0 "$live_ready" none 'GOMAXPROCS=2 go test -p 1 ./internal/agentconfig/ -run Guard'
run_case read-with-variable 0 "$live_ready" none 'canary technical $SYM --json'
run_case positions-to-file 0 "$live_ready" none 'canary positions --json > /tmp/positions.json'

# A here document is text another program reads: a retired name in it is not
# run, a write in it is still refused, and a shell's body is code.
run_case heredoc-retired-text 0 "$live_ready" none $'cat > notes.md <<\'EOF\'\nthe zero kind still means `ibkr`\nEOF'
run_case heredoc-read-text 0 "$live_ready" none $'cat > notes.md <<\'EOF\'\nrun canary status first\nEOF'
run_case heredoc-write-text 2 "$live_ready" none $'cat > notes.md <<\'EOF\'\ncanary staging off\nEOF'
run_case heredoc-substitution 2 "$live_ready" none $'cat <<EOF\n$(canary order cancel 42)\nEOF'
run_case heredoc-shell-retired 2 "$live_ready" none $'bash <<\'EOF\'\nibkr status\nEOF'
run_case heredoc-then-code 2 "$live_ready" none $'cat<<EOF\nx\nEOF\ncanary daemon wipe'
run_case heredoc-hidden-name 2 "$live_ready" none $'FOO=1 bash <<\'EOF\'\ncan\\ary order cancel 42\nEOF'
run_case heredoc-piped-hidden-name 2 "$live_ready" none $'cat <<\'EOF\' | bash\ncan\\ary order cancel 42\nEOF'

# A redirection belongs to its simple command: wherever it stands, the words
# around it stay one invocation, and a write with one is composed.
run_case redirect-mid-place 2 "$live_ready" none 'canary 2>&1 order place --preview-token TOK'
run_case redirect-mid-staging 2 "$live_ready" none 'canary >/dev/null staging order buy SYNTH 10 --limit 100'
run_case redirect-before-verb 2 "$live_ready" none 'canary order >/dev/null place --preview-token TOK'
run_case redirect-mid-policy 2 "$live_ready" none 'canary rules >/dev/null policy set order_limits.max_notional 1'
run_case redirect-mid-settings 2 "$live_ready" none 'canary settings >/dev/null set trading.enabled true'
run_case redirect-mid-wipe 2 "$live_ready" none 'canary daemon >/dev/null wipe'
run_case redirect-mid-submit 2 "$live_ready" none 'canary proposals reduce SYNTH >/dev/null --submit'
run_case redirect-trailing-write 2 "$live_ready" none 'canary order place --preview-token TOK >/dev/null'
run_case redirect-trailing-fd 2 "$live_ready" none 'canary order place --preview-token TOK 2>&1'
run_case redirect-leading 2 "$live_ready" none '>/dev/null canary order place --preview-token TOK'
run_case redirect-leading-fd 2 "$live_ready" none '2>&1 canary daemon wipe'
run_case redirect-both-fd 2 "$live_ready" none 'canary &>/dev/null staging off'
run_case redirect-read-fd 0 "$live_ready" none 'canary status 2>&1'
run_case redirect-read-null 0 "$live_ready" none 'canary status >/dev/null'
run_case redirect-policy-read 0 "$live_ready" none 'canary rules policy --json 2>/dev/null'
run_case redirect-read-file 0 "$live_ready" none 'canary orders open --json > /tmp/x.json'
run_case redirect-read-piped 0 "$live_ready" none 'canary status --json 2>/dev/null | jq .'

# Code handed to another program is judged on its words, whatever the
# language's punctuation: naming the CLI and a write in it is refused.
run_case python-argv-list 2 "$live_ready" none $'python3 -c \'import subprocess; subprocess.run(["canary", "order", "place", "--preview-token", "TOK"])\''
run_case node-argv-list 2 "$live_ready" none $'node -e \'require("child_process").spawnSync("canary", ["order", "place", "--preview-token", "TOK"])\''
run_case perl-system-list 2 "$live_ready" none $'perl -e \'system("canary", "order", "place")\''
run_case ruby-system-list 2 "$live_ready" none $'ruby -e \'system("canary", "order", "place")\''
run_case python-words-split 2 "$live_ready" none $'python3 -c \'import subprocess; a = ["order", "place"]; subprocess.run(["canary"] + a)\''
run_case python-print-mention 0 "$live_ready" none $'python3 -c \'print("canary, order")\''
run_case sh-c-split-name 2 "$live_ready" none $'/bin/sh -c "c\'a\'nary order place --preview-token TOK"'
run_case eval-split-name 2 "$live_ready" none $'eval "c\'a\'nary order place --preview-token TOK"'
run_case retired-sh-c-split 2 "$live_ready" none $'bash -c "i\'b\'kr status"'
run_case env-sh-c 2 "$live_ready" none $'env sh -c "canary \'or\'\'der\' place --preview-token TOK"'
run_case env-split-string 2 "$live_ready" none $'env -i -S "canary \'or\'\'der\' place --preview-token TOK"'
run_case env-xargs 2 "$live_ready" none 'echo order place --preview-token TOK | env xargs canary'
run_case find-exec-quoted-braces 2 "$live_ready" none 'find . -name place -exec canary order "{}" \;'
run_case heredoc-shell-continuation 2 "$live_ready" none $'bash <<\'EOF\'\ncanary \\\norder place --preview-token TOK\nEOF'
run_case heredoc-shell-backslashes 2 "$live_ready" none $'bash <<\'EOF\'\ncanary \\\\\norder place --preview-token TOK\nEOF'
run_case heredoc-python-lines 2 "$live_ready" none $'python3 - <<\'EOF\'\nimport subprocess\nsubprocess.run([\n  "canary",\n  "daemon",\n  "wipe",\n])\nEOF'
run_case heredoc-piped-python 2 "$live_ready" none $'cat <<\'EOF\' | python3\nimport subprocess\nsubprocess.run([\n  "canary",\n  "daemon",\n  "wipe",\n])\nEOF'
run_case herestring-shell 2 "$live_ready" none $'bash <<< "c\'a\'nary daemon wipe"'

# An unknown word in an invocation of the CLI may be any noun or verb, after a
# wrapper or as the command word itself.
run_case env-variable-verb 2 "$live_ready" none 'V=place; env canary order "$V" --preview-token TOK'
run_case variable-name-noun 2 "$live_ready" none 'C=canary; N=order; $C $N place --preview-token TOK'
run_case variable-command-line 2 "$live_ready" none 'R="canary rules policy"; $R set modes.winner_trim=off'
run_case brace-words 2 "$live_ready" none 'canary rules {policy,set} modes.winner_trim=off'
run_case ansi-c-words 2 "$live_ready" none $'$\'canary\' $\'order\' place --preview-token TOK'
run_case ansi-c-read 0 "$live_ready" none $'$\'canary\' status --json'

run_case variable-once-read 0 "$live_ready" none 'B=~/.local/bin/canary; "$B" status'
run_case variable-twice 2 "$live_ready" none 'B=~/.local/bin/canary; B=/bin/ls; $B daemon wipe'
run_case variable-array 2 "$live_ready" none 'A=(canary daemon); "${A[@]}" wipe'
run_case variable-positional 2 "$live_ready" none 'set -- canary daemon wipe; "$@"'
run_case variable-read 2 "$live_ready" none 'read -r c <<<canary; $c daemon wipe'
run_case glob-name 2 "$live_ready" none 'c?nary order place --preview-token TOK'
run_case bracket-name 2 "$live_ready" none 'c[a]nary daemon wipe'
run_case brace-name 2 "$live_ready" none '{ca,}nary daemon wipe'
run_case alias-noun 2 "$live_ready" none $'alias c=\'canary daemon\'; c wipe'
run_case alias-read 0 "$live_ready" none $'alias c=\'canary status\'; c --json'
run_case function-write 2 "$live_ready" none 'f() { canary daemon wipe; }; f'
run_case test-then-read 0 "$live_ready" none '[[ -x ~/.local/bin/canary ]] && canary status'
run_case glob-loop-read 0 "$live_ready" none 'for f in *.go; do gofmt -l "$f"; done; canary status'

# Wrappers stack, take option values and hand their words to shells.
run_case wrapper-redirect 2 "$live_ready" none 'sudo -u someone canary >/dev/null daemon wipe'
run_case wrapper-chain-variable 2 "$live_ready" none 'nice -n 5 env X=1 canary order "$V" --preview-token TOK'
run_case wrapper-value-is-name 2 "$live_ready" none 'sudo -u canary canary daemon wipe'
run_case wrapper-unknown-variable 2 "$live_ready" none 'direnv exec . canary order "$V"'
run_case wrapper-busybox 2 "$live_ready" none 'busybox sh -c "canary daemon wipe"'
run_case wrapper-su 2 "$live_ready" none 'su -c "canary daemon wipe" someone'
run_case wrapper-ssh-quoted 2 "$live_ready" none $'ssh localhost "canary \'or\'\'der\' place --preview-token TOK"'
run_case wrapper-exec-a 2 "$live_ready" none 'exec -a canary canary daemon wipe'
run_case procsub-write 2 "$live_ready" none 'tee >(canary order place --preview-token TOK) </dev/null'
run_case procsub-source 2 "$live_ready" none '. <(echo canary daemon wipe)'
run_case herestring-source 2 "$live_ready" none 'source /dev/stdin <<<"canary daemon wipe"'
run_case pipe-into-shell 2 "$live_ready" none $'cat <<\'EOF\' | sh\ncanary \\\ndaemon wipe\nEOF'
run_case heredoc-before-wrapper 2 "$live_ready" none $'<<\'EOF\' env bash\ncanary daemon wipe\nEOF'
run_case make-recipe 2 "$live_ready" none $'make -f - <<\'EOF\'\nall:\n\tcanary \\\n\t  daemon wipe\nEOF'
run_case osascript-shell 2 "$live_ready" none $'osascript -e \'do shell script "canary daemon wipe"\''
run_case awk-system 2 "$live_ready" none $'awk \'BEGIN{system("canary daemon wipe")}\''
run_case perl-qw 2 "$live_ready" none $'perl -e \'exec qw(canary daemon wipe)\''
run_case python-split-string 2 "$live_ready" none $'python3 -c \'import subprocess as s; s.run("canary rules policy set x=1".split())\''
run_case python-dict-read 0 "$live_ready" none $'python3 -c \'import json; print(json.dumps({"canary": "status"}))\''
run_case find-execdir 2 "$live_ready" none 'find . -execdir canary staging "{}" \;'
run_case xargs-replace-percent 2 "$live_ready" none 'echo off | xargs -I % canary staging %'

# The retired name is refused wherever the shell would run it.
run_case retired-ansi-c-escape 2 "$live_ready" none $'$\'\\x69bkr\' status'
run_case retired-quoted-variable 2 "$live_ready" none 'ibkr"$X" status'
run_case retired-python-system 2 "$live_ready" none $'python3 -c \'import os; os.system("ibkr status")\''
run_case retired-ansi-c 2 "$live_ready" none $'$\'ibkr\' status'
run_case retired-split 2 "$live_ready" none 'ibkr${IFS}status'
run_case retired-coproc 2 "$live_ready" none 'coproc ibkr status'
run_case retired-heredoc-first 2 "$live_ready" none $'<<\'EOF\' bash\nibkr status\nEOF'

# A payload that names the CLI but yields no command is refused; one that
# names nothing passes.
run_payload_case payload-malformed 2 '{"tool_input":{"command":"canary order cancel 42"'
run_payload_case payload-unknown-shape 2 '{"tool_input":{"script":"canary daemon wipe"}}'
run_payload_case payload-cwd-names-repo 0 '{"cwd":"/home/dev/canary","tool_input":{"description":"x"}}'
run_payload_case payload-codex-cmd-read 0 '{"tool_input":{"cmd":"canary positions --json"}}'
run_payload_case payload-codex-cmd-composed 2 '{"tool_input":{"cmd":"canary staging off; true"}}'
run_payload_case payload-empty 0 ''
# An argv array is judged word by word; a shell running one script is that
# script.
run_payload_case payload-argv-data 0 '{"tool_input":{"command":["grep","canary; ibkr","f"]}}'
run_payload_case payload-argv-shell-read 0 '{"tool_input":{"command":["bash","-lc","canary positions --json | jq ."]}}'
run_payload_case payload-argv-shell-composed 2 '{"tool_input":{"command":["/bin/zsh","-c","canary staging off; true"]}}'
run_payload_case payload-argv-write 2 '{"tool_input":{"command":["canary","settings","set","trading.freeze=false"]}}'
run_payload_case payload-other 0 '{"tool_input":{"command":"ls -la"}}'

# Without a binary the shim refuses what may reach the CLI, judged by the tool
# input: the directory and the transcript a host names beside it run nothing.
run_bare_case bare-ls-in-canary 0 "$(host_payload '"ls -la"')"
run_bare_case bare-make-in-canary 0 "$(host_payload '"make build"')"
run_bare_case bare-spaced-members 0 '{ "cwd" : "/home/dev/canary" , "transcript_path" : "/x/canary/y.jsonl", "tool_input" : { "command" : "ls" } }'
run_bare_case bare-canary-read 2 "$(host_payload '"canary status --json"')"
run_bare_case bare-canary-path 2 "$(host_payload '"/home/dev/canary/bin/canary status"')"
run_bare_case bare-glob 2 "$(host_payload '"/home/dev/bin/can?ry status"')"
run_bare_case bare-bracket 2 "$(host_payload '"/home/dev/bin/[c]anary status"')"
run_bare_case bare-split-quotes 2 "$(host_payload '"ca\"na\"ry status"')"
run_bare_case bare-line-continuation 2 "$(host_payload '"can\\\nary status"')"
run_bare_case bare-unicode-escape 2 "$(host_payload '"\u0063anary status"')"
run_bare_case bare-ansi-c 2 "$(host_payload '"$'"'"'\\x63anary'"'"' status"')"
# Text inside the command that imitates the two members is still command text.
run_bare_case bare-forged-member 2 "$(host_payload '"echo \"cwd\":\"canary status\""')"
run_bare_case bare-forged-member-shell 2 '{"tool_input":{"command":"x=\"cwd\": \"; canary status; \""},"cwd":"/x"}'
# A member of that name inside the tool input belongs to the tool.
run_bare_case bare-tool-input-cwd 2 '{"cwd":"/x","tool_input":{"cwd":"canary","command":"ls"}}'
run_payload_case payload-tool-input-cwd-only 2 '{"cwd":"/home/dev/canary","tool_input":{"cwd":"canary daemon wipe"}}'
# A payload the shim cannot take apart is judged whole.
run_bare_case bare-malformed 2 '{"cwd":"/x","tool_input":{"command":"canary order status'
run_bare_case bare-escaped-key 2 '{"\u0063wd":"/home/dev/canary","tool_input":{"command":"ls"}}'

# A command line too long to judge in time is refused when it names the CLI;
# the scan is linear, so a long line that does not stays fast.
long_pad="$(head -c 200000 /dev/zero | tr '\0' 'a')"
run_case long-line-write 2 "$live_ready" none "canary daemon wipe # $long_pad"
run_case long-line-read 0 "$live_ready" none "echo $long_pad"
mid_pad="${long_pad:0:15000}"
run_case mid-line-read 0 "$live_ready" none "canary status --json # $mid_pad"
run_case mid-line-write 2 "$live_ready" none "canary staging off; echo $mid_pad"

for _p in ${_hook_pids[@]+"${_hook_pids[@]}"}; do
  wait "$_p"
done
for _f in "$work"/fail-*; do
  [[ -e "$_f" ]] && fails=$((fails + 1))
done
if [[ "$fails" -gt 0 ]]; then
  echo "$fails hook behavior case(s) failed" >&2
  exit 1
fi
echo "hook behavior: all cases passed"
