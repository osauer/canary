#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Table-driven behavior test for canary-pre-tool-use.sh.
# The hook is a broker guardrail: false-allow lets an agent reach a write
# path, false-block breaks read-only workflows (the v1.14.0 cache blocked
# the exit code the hook must produce. Write-path rows stub the matching
# `canary trading status --json` executable on PATH; read-only rows must decide
set -u

hook_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../claude-plugin/hooks" && pwd)"
hook="${HOOK_UNDER_TEST:-$hook_dir/canary-pre-tool-use.sh}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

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
run_case() {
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
    fails=$((fails + 1))
    return
  fi
  local stub_calls
  stub_calls="$(wc -l <"$stub_log" | tr -d ' ')"
  if [[ "$want_stub" == "none" && "$stub_calls" != "0" ]]; then
    echo "FAIL $name: read-only path invoked canary ($stub_calls calls)" >&2
    fails=$((fails + 1))
    return
  fi
  if [[ "$want_stub" == "status" && "$stub_calls" == "0" ]]; then
    echo "FAIL $name: write path decided without consulting trading status" >&2
    fails=$((fails + 1))
    return
  fi
  if [[ "$want_stub" == "status" ]]; then
    local expected_cli="${cmd%% *}"
    expected_cli="${expected_cli##*/}"
    if ! grep -qx "$expected_cli trading status --json" "$stub_log"; then
      echo "FAIL $name: status lookup did not use the invoked $expected_cli executable" >&2
      sed 's/^/  stub: /' "$stub_log" >&2
      fails=$((fails + 1))
      return
    fi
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
run_case path-arg-git 0 "$live_ready" none 'git -C /Users/osauer/dev/ibkr status --short'
run_case path-arg-nested 0 "$live_ready" none 'ls /Users/osauer/dev/ibkr/.claude/worktrees'
run_case path-arg-grep 0 "$live_ready" none 'grep -n ibkr claude-plugin/hooks/canary-pre-tool-use.sh'
# Quote normalization strips the pattern's quotes before tokenizing, so a
# retired spelling inside a search pattern must still read as an argument.
run_case pattern-arg-quoted 0 "$live_ready" none "grep -cE 'legacy/ibkr' Makefile"
run_case repo-path-grep 0 "$live_ready" none 'grep -rln "pattern" /Users/osauer/dev/ibkr --include="*_test.go"'
run_case path-arg-canary 0 "$live_ready" none 'git -C /srv/canary log --oneline -3'
run_case path-arg-then-write 2 "$live_ready" none 'git -C /Users/osauer/dev/ibkr status; canary settings set trading.freeze=true'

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
run_case cd-primary-tree 0 "$live_ready" none 'cd /Users/osauer/dev/ibkr'
run_case cd-trailing-slash 0 "$live_ready" none 'cd /Users/osauer/dev/ibkr/'
run_case cd-then-read 0 "$live_ready" none 'cd /Users/osauer/dev/ibkr && canary status --json'
run_case cd-then-write 2 "$live_ready" none 'cd /Users/osauer/dev/ibkr && canary settings set trading.freeze=true'

# The project hook leaves the canonical release invocation to execpolicy and
# the release target's own gates.
run_case release-target 0 "$live_ready" none 'make release RELEASE_VERSION=v9.9.9'

if [[ "$fails" -gt 0 ]]; then
  echo "$fails hook behavior case(s) failed" >&2
  exit 1
fi
echo "hook behavior: all cases passed"
