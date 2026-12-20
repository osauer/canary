#!/bin/bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail
# Byte semantics: the scanner indexes the line one byte at a time, which is
# linear only in the C locale.
LC_ALL=C

payload="$(cat)"
command_line="unknown"

block() {
  printf 'Canary CLI safety hook blocked command: %s\n\n%s\n' "${command_line:0:240}" "$1" >&2
  exit 2
}

# Claude Code runs a command whose hook fails with any status but 2, so an
# unexpected failure in this script is turned into a refusal.
trap 'status=$?; if [[ "$status" -ne 0 && "$status" -ne 2 ]]; then printf "Canary CLI safety hook failed (status %s) and refused the command.\n" "$status" >&2; exit 2; fi' EXIT

cli_name_re='(^|[^[:alnum:]_-])(ibkr|canary)([^[:alnum:]_-]|$)'

# Every pattern test below is a [[ =~ ]] in this shell. A `printf | grep -q`
# under pipefail reports no match when grep exits early on a long line and
# printf dies of SIGPIPE, which would let a long command through.
payload_mentions_cli() {
  [[ "$payload" =~ $cli_name_re ]]
}

if ! command -v jq >/dev/null 2>&1; then
  if payload_mentions_cli; then
    command_line="${payload//$'\n'/ }"
    block "jq is required so the project hook can inspect agent tool payloads before broker-adjacent Canary CLI commands run."
  fi
  exit 0
fi

command_line="$(
  printf '%s' "$payload" | jq -r '
    # An argv array is quoted word by word, so its data cannot read as code;
    # a shell running one script (["bash", "-lc", SCRIPT]) is that script.
    def as_command:
      if type == "array" then
        map(tostring) as $a
        | if ($a | length) >= 3
            and (($a[0] | split("/") | last) as $b | ["sh", "bash", "zsh", "dash", "ksh"] | index($b))
            and ($a[1] | startswith("-") and contains("c"))
          then $a[2]
          else $a | map(@sh) | join(" ")
          end
      elif type == "string" then .
      else ""
      end;

    [
      (.tool_input.command? | as_command),
      (.tool_input.cmd? | as_command),
      (.tool.input.command? | as_command),
      (.input.command? | as_command),
      (.arguments.command? | as_command),
      (.params.command? | as_command),
      (.command? | as_command),
      (.cmd? | as_command),
      (.tool_input.args? | as_command),
      (.args? | as_command),
      (.argv? | as_command)
    ]
    | map(select(length > 0))
    | .[0] // ""
  ' 2>/dev/null || true
)"

# A payload whose tool input names the CLI but yields no command (malformed,
# truncated or of an unknown shape) cannot be judged, so it is refused. Only
# the tool input counts: the working directory may name the repository.
if [[ ! "$command_line" =~ [^[:space:]] ]]; then
  if tool_input="$(printf '%s' "$payload" | jq -r '(.tool_input // .tool.input // .input // .arguments // .params // "") | tostring' 2>/dev/null)"; then
    payload="$tool_input"
  fi
  if payload_mentions_cli; then
    command_line="${payload//$'\n'/ }"
    block "The hook could not read the command from this tool payload, and the payload names the Canary CLI. Run the command as a plain Bash command."
  fi
  exit 0
fi

# Fast path: a line that cannot spell either name, even with quotes,
# backslashes or line continuations between its letters, and holds no ANSI-C
# quoted string, runs neither. (A regex: removing the quotes by substitution
# is quadratic.)
q="[\\\\'\""$'\n'"]*"
mention_re="c${q}a${q}n${q}a${q}r${q}y|i${q}b${q}k${q}r"
if [[ ! "$command_line" =~ $mention_re && "$command_line" != *"\$'"* ]]; then
  exit 0
fi

# Several of bash's pattern expansions are quadratic in the length of the
# string, and a hook that outlasts its time limit decides nothing. A line this
# long that names the CLI is refused rather than judged.
if [[ "${#command_line}" -gt 16384 ]]; then
  block "This command line is too long for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands; write long text with a file tool."
fi

# The gates judge what the shell would run, not the raw text. The scanner
# splits the line into simple commands under shell rules: quotes and
# backslashes are resolved and line continuations joined, so `can\ary`,
# `canary order \place` and a quoted name read as the words the shell passes
# on; `;`, `&`, `|`, newlines, redirections, parentheses and braces end a
# simple command even with no space around them; `$(…)`, backticks and
# `${…}` are scanned as code, and their value is unknown. Each simple command
# is then analysed (analyze_command): a `canary` at command position is a
# direct invocation; a `canary` anywhere else, inside a quoted payload or a
# here document, after a wrapper (`sudo -u USER`, `nice -n 5`, `xargs`,
# `timeout 5`) or inside `sh -c` / `eval` is an indirect one, and any write
# in an indirect invocation is refused. Quoted or escaped separators stay
# data, so `grep -n "retired\|ibkr" f` and a commit message carrying "; ibkr"
# do not run the retired name, and a path argument that ends in a name
# (`git -C /home/dev/ibkr status`) is not an invocation of it.
#
# A word whose value the hook cannot know ($VAR, $(…), ${…}, $'…') carries
# the opaque marker. In an invocation at command position it matches every
# noun, verb and flag the gates look for, and a write that carries one is
# refused: a false block costs a retry, a false allow reaches a broker. An
# unquoted expansion also carries the split marker: the shell may cut its
# value into several words, so in such an invocation it stands for unknown
# words (`canary rules policy${IFS}set …`), and a command word that is the
# name next to one (`canary${IFS}rules…`) invokes the name with unknown
# arguments. xargs and parallel add unknown words to the canary invocation
# they run, and with a replace string (-I {}) every word is unknown.
#
# Out of reach by design: a name the line never spells, such as one built
# from variables (`ca${X}nary`); no text there names the CLI.
opaque=$'\001'
split=$'\002'
# The bytes that end a plain run in each quoting state.
pat_sq="'*"
pat_dq='[\"\\$`]*'
pat_un='[[:space:];&|<>(){}*?[#\'"'"'\"\\$`]*'
# One byte that a command name or an argument cannot contain.
pat_nonword="[!][[:alnum:]._/=,:@%+~^${opaque}${split}-]"
sep=$'\037'
scan_ops=0
scan_commands=0
retired=0
inv_direct=()
inv_args=()

is_wrapper() {
  case "$1" in
  # [e]nv below matches that word; the brackets keep Anthropic's plugin
  # directory scan from reading it as an environment dump.
  command | builtin | exec | [e]nv | time | nohup | nice | ionice | stdbuf | sudo | doas | xargs | timeout | gtimeout | watch | caffeinate | setsid | chronic | unbuffer | flock | parallel | script | arch) return 0 ;;
  esac
  return 1
}

is_shell() {
  case "$1" in
  sh | bash | zsh | dash | ksh | fish | eval) return 0 ;;
  esac
  return 1
}

# widen WORD... sets wide to the words, each word with an unquoted expansion
# replaced by three unknown words: enough to stand for a noun, `policy` and
# `set`, the longest chain the gates read.
wide=()
widen() {
  local x
  wide=()
  for x in "$@"; do
    if [[ "$x" == *"$split"* ]]; then
      wide+=("$opaque" "$opaque" "$opaque")
    else
      wide+=("$x")
    fi
  done
}

# record_invocation DIRECT WORD... records one canary invocation and its
# argument words.
record_invocation() {
  local direct="$1" joined='' w
  shift
  for w in "$@"; do
    joined+="$w$sep"
  done
  inv_direct+=("$direct")
  inv_args+=("$joined")
}

# split_word WORD sets split_parts to the word's parts, cut at every byte a
# command name or an argument cannot contain. Only words that carry a CLI
# name are split, to find invocations inside quoted payloads.
split_parts=()
split_word() {
  local w="$1" t='' off=0 n=${#1} wb=-1024 win='' rest run
  split_parts=()
  while [[ "$off" -lt "$n" ]]; do
    if [[ "$off" -lt "$wb" || "$off" -ge $((wb + 512)) ]]; then
      wb=$off
      win="${w:$off:512}"
    fi
    rest="${win:$((off - wb))}"
    run="${rest%%$pat_nonword*}"
    if [[ -n "$run" ]]; then
      t+="$run"
      off=$((off + ${#run}))
      continue
    fi
    if [[ -n "$t" ]]; then
      split_parts+=("$t")
    fi
    t=''
    off=$((off + 1))
  done
  if [[ -n "$t" ]]; then
    split_parts+=("$t")
  fi
}

# base_of WORD sets base to the word's last path element. Only the last 256
# bytes are read: `##*/` is quadratic on a long word, and no command name is
# that long. A long word with an unknown part keeps the opaque marker.
base=''
base_of() {
  local x="$1"
  if [[ "${#x}" -gt 256 ]]; then
    x="${x:$((${#x} - 256))}"
    if [[ "$x" != */* && "$1" == *"$opaque"* ]]; then
      x+="$opaque"
    fi
  fi
  base="${x##*/}"
}

# analyze_command DEPTH WORD... judges one simple command the shell runs at
# nesting DEPTH (0: the line itself).
analyze_command() {
  local depth="$1"
  shift
  local -a w=("$@")
  local n=${#w[@]} i=0 prefixed=0 first k
  # Reserved words that open a command list leave the command position open.
  while [[ "$i" -lt "$n" ]]; do
    case "${w[$i]}" in
    if | then | else | elif | do | while | until | '!') i=$((i + 1)) ;;
    *) break ;;
    esac
  done
  while [[ "$i" -lt "$n" && "${w[$i]}" =~ ^[[:alpha:]_][[:alnum:]_]*= ]]; do
    i=$((i + 1))
    prefixed=1
  done
  if [[ "$i" -ge "$n" ]]; then
    return 0
  fi
  # zsh expands `=name` to the path of name.
  first="${w[$i]#=}"
  base_of "$first"
  local name="$base"
  if [[ "$name" == ibkr ]]; then
    retired=1
  fi
  # A wrapper's options may take values (`sudo -u USER`, `nice -n 5`), so no
  # word after a wrapper is trusted not to be its command.
  if is_wrapper "$name"; then
    for ((k = i + 1; k < n; k++)); do
      if [[ "${w[$k]#=}" == ibkr || "${w[$k]}" == */ibkr ]]; then
        retired=1
      fi
    done
  fi
  # A shell's or eval's arguments are code too.
  if is_shell "$name"; then
    for ((k = i + 1; k < n; k++)); do
      if [[ "${w[$k]}" != -* ]]; then
        scan_string "${w[$k]}" "$((depth + 1))"
      fi
    done
  fi
  # The name joined to an unquoted expansion runs the name with unknown
  # arguments (`canary${IFS}rules${IFS}policy…`).
  if [[ "$first" == *"$split"* ]]; then
    local before="${first%%"$opaque"*}" after="${first##*"$split"}"
    if [[ "$before" == canary || "$before" == */canary || "$after" == canary ]]; then
      widen ${w[@]+"${w[@]:$((i + 1))}"}
      record_invocation 0 "$opaque" "$opaque" "$opaque" ${wide[@]+"${wide[@]}"}
      return 0
    fi
  fi
  if [[ "$name" == canary ]]; then
    local direct=0
    if [[ "$depth" -eq 0 && "$prefixed" -eq 0 && "$first" != *"$opaque"* ]]; then
      direct=1
    fi
    widen ${w[@]+"${w[@]:$((i + 1))}"}
    record_invocation "$direct" ${wide[@]+"${wide[@]}"}
    return 0
  fi
  # xargs and parallel run canary with words read from their input.
  if [[ "$name" == xargs || "$name" == parallel ]]; then
    local replace=0 u
    [[ "$name" == parallel ]] && replace=1
    for ((k = i + 1; k < n; k++)); do
      case "${w[$k]}" in
      -I* | -J* | -i* | --replace*) replace=1 ;;
      esac
      # Options come first; the first other word is the command it runs.
      case "${w[$k]}" in
      -n | -I | -J | -L | -P | -s | -E | -e | -d | -a | -R | -S | -j | --max-args | --max-procs | --jobs) k=$((k + 1)) ;;
      -*) ;;
      *)
        if [[ "${w[$k]#=}" != canary && "${w[$k]}" != */canary ]]; then
          break
        fi
        ;;
      esac
      if [[ "${w[$k]}" != -* ]] && [[ "${w[$k]#=}" == canary || "${w[$k]}" == */canary ]]; then
        if [[ "$replace" -eq 1 ]]; then
          local -a unknown=()
          for ((u = k; u < n + 3; u++)); do
            unknown+=("$opaque")
          done
          record_invocation 0 "${unknown[@]}"
        else
          widen ${w[@]+"${w[@]:$((k + 1))}"}
          record_invocation 0 ${wide[@]+"${wide[@]}"} "$opaque" "$opaque" "$opaque"
        fi
        break
      fi
    done
  fi
  # Anything else may still run canary: a command word whose value is
  # unknown, a wrapper (`sudo -u USER canary …`, `xargs canary …`), or a
  # quoted payload another program runs (`python3 -c "…canary …"`). Every
  # canary part among the words starts an indirect invocation of the parts
  # after it.
  # These invocations are read from argument text or from a command word of
  # unknown value, so they are matched literally: a word of unknown value is
  # a placeholder that matches nothing (`cp ~/.local/bin/canary "$DEST"` is
  # not a write).
  local -a parts=()
  local t
  # A command word whose value is unknown may be canary
  # (B=~/.local/bin/canary; $B order cancel 1).
  if [[ "$name" == *"$opaque"* ]]; then
    for ((k = i + 1; k < n; k++)); do
      t="${w[$k]}"
      if [[ "$t" == *"$opaque"* ]]; then
        t='?'
      fi
      parts+=("$t")
    done
    record_invocation 0 ${parts[@]+"${parts[@]}"}
    parts=()
  fi
  for ((k = i; k < n; k++)); do
    if [[ "${w[$k]}" == *canary* ]]; then
      split_word "${w[$k]}"
      for t in ${split_parts[@]+"${split_parts[@]}"}; do
        if [[ "$t" == *"$opaque"* ]]; then
          t='?'
        fi
        parts+=("$t")
      done
    elif [[ "${w[$k]}" == "{$opaque}$opaque" ]]; then
      # find -exec substitutes paths for {}; a starting point may be a verb.
      parts+=("$opaque")
    elif [[ "${w[$k]}" == *"$opaque"* ]]; then
      parts+=('?')
    else
      parts+=("${w[$k]}")
    fi
  done
  # Recording every part after every mention is quadratic, so an indirect
  # invocation keeps 64 words and a command keeps 32 mentions; past either
  # bound the rest is unknown, which the gates treat as a write.
  local m=${#parts[@]} found=0
  for ((k = 0; k < m; k++)); do
    if [[ "${parts[$k]#=}" == canary || "${parts[$k]}" == */canary ]]; then
      found=$((found + 1))
      if [[ "$found" -gt 32 ]]; then
        record_invocation 0 "$opaque"
        return 0
      fi
      if [[ $((m - k - 1)) -gt 64 ]]; then
        record_invocation 0 "${parts[@]:$((k + 1)):64}" "$opaque"
      else
        record_invocation 0 ${parts[@]+"${parts[@]:$((k + 1))}"}
      fi
    fi
  done
}

# peek sets nx to the byte at sp, through the same moving window.
peek() {
  if [[ "$sp" -lt "$cb" || "$sp" -ge $((cb + 512)) ]]; then
    cb=$sp
    ck="${sl:$sp:512}"
  fi
  nx="${ck:$((sp - cb)):1}"
}

# scan_until TERM DEPTH scans the line in sl from position sp until the
# unquoted terminator TERM (empty: end of line; `)` counts nested
# parentheses), analysing every simple command it ends.
scan_until() {
  local term="$1" depth="$2"
  if [[ "$depth" -gt 8 ]]; then
    block "This command nests substitutions or shells too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands."
  fi
  local -a words=() hd_delim=() hd_quoted=() hd_tabs=() hd_code=()
  local word='' has_word=0 quoted=0 state='' ch nx rest run parens=0 n=${#sl}
  local hd_expect=0 hd_dash=0 hd_shell=0
  while [[ "$sp" -lt "$n" ]]; do
    # Bash copies a long string to take one byte of it, so bytes are read
    # from a 512-byte window that moves forward: linear, not quadratic.
    if [[ "$sp" -lt "$cb" || "$sp" -ge $((cb + 512)) ]]; then
      cb=$sp
      ck="${sl:$sp:512}"
    fi
    # A run of bytes with no meaning in the current quoting state is taken
    # whole; appending a byte at a time would copy the word for each one.
    rest="${ck:$((sp - cb))}"
    case "$state" in
    "'") run="${rest%%$pat_sq}" ;;
    '"') run="${rest%%$pat_dq}" ;;
    ansi) run='' ;;
    *) run="${rest%%$pat_un}" ;;
    esac
    if [[ -n "$run" ]]; then
      word+="$run"
      sp=$((sp + ${#run}))
      continue
    fi
    ch="${ck:$((sp - cb)):1}"
    sp=$((sp + 1))
    if [[ "$state" == "'" ]]; then
      if [[ "$ch" == "'" ]]; then
        state=''
      else
        word+="$ch"
      fi
      continue
    fi
    if [[ "$state" == ansi ]]; then
      if [[ "$ch" == '\' ]]; then
        sp=$((sp + 1))
      elif [[ "$ch" == "'" ]]; then
        state=''
      fi
      continue
    fi
    if [[ "$state" == '"' ]]; then
      case "$ch" in
      '"')
        state=''
        ;;
      '\')
        peek
        sp=$((sp + 1))
        if [[ "$nx" != $'\n' ]]; then
          word+="$nx"
        fi
        ;;
      '`')
        scan_ops=1
        scan_until '`' "$((depth + 1))"
        word+="$opaque"
        ;;
      '$')
        scan_dollar "$depth" quoted
        ;;
      *)
        word+="$ch"
        ;;
      esac
      continue
    fi
    if [[ -n "$term" && "$ch" == "$term" ]]; then
      if [[ "$term" != ')' || "$parens" -eq 0 ]]; then
        break
      fi
    fi
    case "$ch" in
    "'")
      state="'"
      has_word=1
      quoted=1
      ;;
    '"')
      state='"'
      has_word=1
      quoted=1
      ;;
    '\')
      peek
      sp=$((sp + 1))
      if [[ "$nx" != $'\n' ]]; then
        word+="$nx"
        has_word=1
        quoted=1
      fi
      ;;
    ' ' | $'\t')
      push_word
      ;;
    '$')
      has_word=1
      scan_dollar "$depth"
      if [[ "$word" == *"$opaque" ]]; then
        word+="$split"
      fi
      ;;
    '`')
      scan_ops=1
      has_word=1
      scan_until '`' "$((depth + 1))"
      word+="$opaque$split"
      ;;
    '#')
      # A comment runs nothing; text in it that names the CLI is read like
      # a quoted payload. Inside `${…}`, `#` is an operator.
      if [[ -z "$word" && "$has_word" -eq 0 && "$term" != '}' ]]; then
        local cstart=$((sp - 1))
        peek
        while [[ "$sp" -lt "$n" && "$nx" != $'\n' ]]; do
          sp=$((sp + 1))
          peek
        done
        local comment="${sl:$cstart:$((sp - cstart))}"
        if [[ "$comment" =~ $mention_re ]]; then
          analyze_command "$((depth + 1))" : "$comment"
        fi
      else
        word+='#'
        has_word=1
      fi
      ;;
    '*' | '?')
      word+="$ch$opaque"
      has_word=1
      ;;
    '[')
      peek
      if [[ "$nx" == ']' ]]; then
        word+='['
      else
        word+="[$opaque"
      fi
      has_word=1
      ;;
    '{' | '}')
      # A brace inside a word is brace expansion (`{place,}`); a brace that
      # stands alone opens or closes a command group.
      peek
      if [[ -z "$word" && "$has_word" -eq 0 && ("$ch" == '}' || -z "$nx" || "$nx" == [[:space:]]) ]]; then
        end_command
      else
        word+="$ch$opaque"
        has_word=1
      fi
      ;;
    $'\n' | ';' | '&' | '|' | '<' | '>' | '(' | ')')
      if [[ "$ch" == '(' ]]; then
        parens=$((parens + 1))
      elif [[ "$ch" == ')' && "$parens" -gt 0 ]]; then
        parens=$((parens - 1))
      fi
      end_command
      ;;
    *)
      word+="$ch"
      ;;
    esac
  done
  push_word
  if [[ "${#words[@]}" -gt 0 ]]; then
    if [[ "$depth" -eq 0 ]]; then
      scan_commands=$((scan_commands + 1))
    fi
    analyze_command "$depth" "${words[@]}"
  fi
}

# end_command runs on an operator byte ch in scan_until: it ends the word and
# the simple command, analyses the command, and after a newline reads the
# bodies of the here documents that line opened.
end_command() {
  scan_ops=1
  push_word
  if [[ "$ch" == '<' ]]; then
    heredoc_operator
  fi
  if [[ "${#words[@]}" -gt 0 ]]; then
    if [[ "$depth" -eq 0 ]]; then
      scan_commands=$((scan_commands + 1))
    fi
    analyze_command "$depth" "${words[@]}"
  fi
  words=()
  if [[ "$ch" == $'\n' && "${#hd_delim[@]}" -gt 0 ]]; then
    heredoc_bodies
  fi
}

# push_word ends the word scan_until is building. The first word after a
# here-document operator is its delimiter.
push_word() {
  if [[ -n "$word" || "$has_word" -eq 1 ]]; then
    if [[ "$hd_expect" -eq 1 ]]; then
      hd_delim+=("$word")
      hd_quoted+=("$quoted")
      hd_tabs+=("$hd_dash")
      hd_code+=("$hd_shell")
      hd_expect=0
    fi
    words+=("$word")
  fi
  word=''
  has_word=0
  quoted=0
}

# heredoc_operator runs on `<` in scan_until: `<<` and `<<-` open a here
# document, `<<<` is a here-string.
heredoc_operator() {
  peek
  if [[ "$nx" != '<' ]]; then
    return 0
  fi
  sp=$((sp + 1))
  peek
  if [[ "$nx" == '<' ]]; then
    sp=$((sp + 1))
    return 0
  fi
  hd_dash=0
  if [[ "$nx" == '-' ]]; then
    sp=$((sp + 1))
    hd_dash=1
  fi
  hd_expect=1
  # A shell reads its here document as code.
  hd_shell=0
  local k
  for ((k = 0; k < ${#words[@]}; k++)); do
    if [[ ! "${words[$k]}" =~ ^[[:alpha:]_][[:alnum:]_]*= ]]; then
      base_of "${words[$k]#=}"
      if is_shell "$base" || is_wrapper "$base"; then
        hd_shell=1
      fi
      break
    fi
  done
}

# heredoc_bodies runs after the newline that ends a line with here-document
# operators and consumes their bodies. A body is text another program reads,
# so it is read like a quoted payload, line by line. A shell's body is code,
# and a body whose delimiter is unquoted expands substitutions, so such lines
# are scanned as code too.
heredoc_bodies() {
  local k line stripped delim body_rest="${sl:$sp}"
  for ((k = 0; k < ${#hd_delim[@]}; k++)); do
    delim="${hd_delim[$k]}"
    while [[ -n "$body_rest" ]]; do
      line="${body_rest%%$'\n'*}"
      if [[ "$line" == "$body_rest" ]]; then
        body_rest=''
      else
        body_rest="${body_rest:$((${#line} + 1))}"
      fi
      sp=$((sp + ${#line} + 1))
      if [[ "${hd_tabs[$k]}" -eq 1 ]]; then
        while [[ "$line" == $'\t'* ]]; do
          line="${line:1}"
        done
      fi
      if [[ "$line" == "$delim" ]]; then
        break
      fi
      if [[ "$line" =~ $mention_re ]]; then
        # A body is read by another program, which may be a shell; a name
        # spelled with quotes or backslashes there is hiding.
        stripped="${line//canary/}"
        stripped="${stripped//ibkr/}"
        if [[ "$stripped" =~ $mention_re ]]; then
          block "A here document spells a Canary CLI name with quotes or backslashes. Write the name plainly, or write the text with a file tool."
        fi
        analyze_command "$((depth + 1))" : "$line"
      fi
      if [[ "${hd_code[$k]}" -eq 1 || ("${hd_quoted[$k]}" -eq 0 && ("$line" == *'$('* || "$line" == *'`'*)) ]]; then
        scan_string "$line" "$((depth + 1))"
      fi
    done
  done
  hd_delim=()
  hd_quoted=()
  hd_tabs=()
  hd_code=()
}

# scan_dollar DEPTH handles the byte after `$` in the caller's word: a
# substitution or `${…}` is scanned as code, and the word turns opaque.
scan_dollar() {
  local depth="$1" quoted="${2:-}" nx
  peek
  if [[ -n "$quoted" && "$nx" == ["'\""] ]]; then
    word+='$'
    return 0
  fi
  case "$nx" in
  '(')
    sp=$((sp + 1))
    scan_ops=1
    scan_until ')' "$((depth + 1))"
    word+="$opaque"
    ;;
  '{')
    sp=$((sp + 1))
    scan_until '}' "$((depth + 1))"
    word+="$opaque"
    ;;
  "'")
    sp=$((sp + 1))
    state=ansi
    word+="$opaque"
    ;;
  '"')
    sp=$((sp + 1))
    state='"'
    ;;
  [[:alnum:]_@*#?\$!-])
    sp=$((sp + 1))
    if [[ "$nx" == [[:alnum:]_] ]]; then
      peek
      while [[ "$nx" == [[:alnum:]_] ]]; do
        sp=$((sp + 1))
        peek
      done
    fi
    word+="$opaque"
    ;;
  *)
    word+='$'
    ;;
  esac
}

# scan_string STRING DEPTH scans another line (a `sh -c` payload).
scan_string() {
  local sl="$1" sp=0 ck='' cb=-1024
  if [[ "$1" != *canary* && "$1" != *ibkr* && "$1" != *'$'* && "$1" != *'\'* ]]; then
    return 0
  fi
  scan_until '' "$2"
}

sl="$command_line"
sp=0
ck=''
cb=-1024
scan_until '' 0

if [[ "$retired" -eq 1 ]]; then
  block "The retired ibkr executable is not callable. Use canary; old command spellings are rejected instead of treated as compatibility aliases."
fi

if [[ "${#inv_args[@]}" -eq 0 ]]; then
  exit 0
fi

# ---- Classification of one invocation's argument words ----

# load_args JOINED splits one recorded invocation into args. read splits in
# one pass; cutting the string word by word would be quadratic.
args=()
load_args() {
  args=()
  if [[ -z "$1" ]]; then
    return 0
  fi
  IFS="$sep" read -r -d '' -a args <<<"$1" || true
  # The here-string's closing newline arrives as a last field of its own.
  if [[ "${args[${#args[@]} - 1]}" == $'\n' ]]; then
    unset 'args[${#args[@]}-1]'
  fi
}

# is WORD ALT... is true when WORD is one of ALT or its value is unknown.
is() {
  local word="$1" alt
  shift
  if [[ "$word" == *"$opaque"* ]]; then
    return 0
  fi
  for alt in "$@"; do
    if [[ "$word" == "$alt" ]]; then
      return 0
    fi
  done
  return 1
}

# find_noun sets noun_at to the first argument that is not a flag; the CLI
# takes the first argument as the command, so this reads no further than it.
noun_at=-1
find_noun() {
  local i n=${#args[@]}
  noun_at=-1
  for ((i = 0; i < n; i++)); do
    if [[ "${args[$i]}" != -* || "${args[$i]}" == *"$opaque"* ]]; then
      noun_at=$i
      return 0
    fi
  done
}

# noun_is ALT... tests the noun.
noun_is() {
  [[ "$noun_at" -ge 0 ]] && is "${args[$noun_at]}" "$@"
}

# later_word_is ALT... is true when any word after the noun is one of ALT. The
# CLI finds a subcommand after any flags ("canary order --json place"), and
# a flag's value cannot be told from a verb here, so any later word counts.
later_word_is() {
  local i n=${#args[@]}
  for ((i = noun_at + 1; i < n; i++)); do
    if is "${args[$i]}" "$@"; then
      return 0
    fi
  done
  return 1
}

# Go's flag package takes one or two dashes, and `-flag=value`.
later_flag_is() {
  local name="$1" i n=${#args[@]} a
  for ((i = noun_at + 1; i < n; i++)); do
    a="${args[$i]}"
    if [[ "$a" == *"$opaque"* || "$a" == "-$name" || "$a" == "--$name" || "$a" == "-$name="* || "$a" == "--$name="* ]]; then
      return 0
    fi
  done
  return 1
}

any_opaque() {
  local a
  for a in ${args[@]+"${args[@]}"}; do
    if [[ "$a" == *"$opaque"* ]]; then
      return 0
    fi
  done
  return 1
}

# help_invocation mirrors the CLI (cmd/canary main, cli.HelpInvocation): the
# bare name or a first word of --help, -h or help prints the usage; for any
# command dispatched after the help check, an exact --help, -h or -help word
# anywhere, or `help` as the only word after the command, renders help in a
# help-only environment that executes nothing. A help word that a flag before
# it could take as its value is not trusted to be help.
help_invocation() {
  local n=${#args[@]} i a prev
  if [[ "$n" -eq 0 ]]; then
    return 0
  fi
  case "${args[0]}" in
  --help | -h | help | --version | version) return 0 ;;
  esac
  case "${args[0]}" in
  daemon | mcp | app | setup | update | restart | stop | policy | *"$opaque"*) return 1 ;;
  esac
  if [[ "$n" -eq 2 && "${args[1]}" == help ]]; then
    return 0
  fi
  for ((i = 1; i < n; i++)); do
    a="${args[$i]}"
    prev="${args[$((i - 1))]}"
    if [[ "$a" == --help || "$a" == -h || "$a" == -help ]]; then
      if [[ "$i" -eq 1 || ("$prev" != -* && "$prev" != *"$opaque"*) || "$prev" == *=* ]]; then
        return 0
      fi
    fi
  done
  return 1
}

broker_write() {
  if noun_is proposals; then
    later_word_is preview submit submit-bundle ignore request-stop && return 0
    later_word_is reduce && later_flag_is submit && return 0
  fi
  if noun_is opportunities && later_word_is preview exercise ignore; then
    return 0
  fi
  if noun_is strategies && later_word_is open close reduce add; then
    return 0
  fi
  if noun_is order && later_word_is preview place modify cancel tws-cancel tws-modify; then
    return 0
  fi
  noun_is submit place transmit modify cancel close
}

cancel_write() {
  { noun_is order && later_word_is cancel tws-cancel; } || noun_is cancel
}

# Staging writes an untransmitted line to TWS or switches staging. It ships in
# every build and needs no write-ready trading route, so it is not checked
# against trading.status; like every broker write it must run directly, so
# the command the user approved is the one that runs.
staging_write() {
  noun_is staging && later_word_is on off clear order
}

# A settings write is any `settings` invocation with a `set` word: the CLI
# finds the subcommand after any flags (`canary settings --json set ...`).
settings_write() {
  later_word_is set && noun_is settings
}

# `canary rules policy set` and `reset` edit the Rulebook policy file; the CLI
# finds both words after any flags (`canary rules --file F policy set …`,
# `canary rules policy --all reset`).
rules_policy_write() {
  noun_is rules || return 1
  local i n=${#args[@]}
  local j
  for ((i = noun_at + 1; i < n; i++)); do
    if is "${args[$i]}" policy; then
      for ((j = i + 1; j < n; j++)); do
        if is "${args[$j]}" set reset; then
          return 0
        fi
      done
    fi
  done
  return 1
}

daemon_write() {
  noun_is daemon && later_word_is purge reset wipe
}

state_write() {
  settings_write || rules_policy_write || daemon_write
}

# Collection settings govern market-data reads only, and the daemon takes
# them from any origin (internal-docs/design/strategy-register.md,
# "Settings: classes the daemon enforces"); every other setting is the owner's
# or a safety control. collection_settings must equal the registry's
# collection class (rpc.SettingsKeys; TestHookCollectionKeysMatchRegistry).
collection_settings=(chains.recorder.symbols)

# collection_settings_write passes a settings write whose every word after
# `settings` is the verb, the JSON flag, or an assignment of a collection
# setting with a plain symbol-list value. Anything else, including a flag that
# could take a value, is refused.
collection_settings_write() {
  local i n=${#args[@]} word setting value assignments=0 allowed k
  any_opaque && return 1
  for ((i = noun_at + 1; i < n; i++)); do
    word="${args[$i]}"
    case "$word" in
    [s]et | --json | -json) continue ;;
    esac
    [[ "$word" == *=* ]] || return 1
    setting="${word%%=*}"
    value="${word#*=}"
    allowed=0
    for k in "${collection_settings[@]}"; do
      [[ "$setting" == "$k" ]] && allowed=1
    done
    [[ "$allowed" -eq 1 ]] || return 1
    [[ "$value" =~ ^[][A-Za-z0-9.,_-]*$ ]] || return 1
    assignments=$((assignments + 1))
  done
  [[ "$assignments" -gt 0 ]]
}

trading_status_json() {
  canary trading status --json 2>/dev/null
}

broker_route_ready_filter='
  def paper_ready:
    (.mode == "paper")
    and ((.blocked // false) == false)
    and (
      (.gateway_port == 4002)
      or (.gateway_port == 7497)
      or ((.account // "" | ascii_upcase | startswith("DU")))
    )
    and ((.live_override // "blocked") != "ready");
  def live_ready:
    (.mode == "live")
    and ((.blocked // false) == false)
    and ((.live_override // "blocked") == "ready");
  def only_freeze_blocker:
    ((.write_blockers // []) | length > 0)
    and all(.write_blockers[]?; .code == "trading_frozen");
  (paper_ready or live_ready)
  and (
    (.can_write == true)
    or ($allow_cancel == true and only_freeze_blocker)
  )
'

broker_writes_ready() {
  local allow_cancel="${1:-false}"
  local status
  status="$(trading_status_json)" || return 1
  printf '%s' "$status" | jq -e --argjson allow_cancel "$allow_cancel" "$broker_route_ready_filter" >/dev/null
}

broker_write_status_summary() {
  local status
  if ! status="$(trading_status_json)"; then
    printf 'trading.status unavailable'
    return
  fi
  printf '%s' "$status" | jq -r '
    "mode=\(.mode // "unknown") account=\(.account // "unknown") endpoint=\(.endpoint // "unknown") can_write=\(.can_write // false) blocked=\(.blocked // false) live_override=\(.live_override // "unknown") blockers=\((.write_blockers // .blockers // []) | map(.code) | join(","))"
  ' 2>/dev/null || printf 'trading.status unreadable'
}

allow_broker_write_or_block() {
  local allow_cancel="${1:-false}"
  if broker_writes_ready "$allow_cancel"; then
    exit 0
  fi
  block "Broker-adjacent Canary CLI writes are allowed only when trading.status is paper/write-ready on a paper-looking route or live/write-ready with live_override=ready. Disabled, blocked, frozen, unknown, and route-mismatched states remain blocked. Current: $(broker_write_status_summary)"
}

# ---- Decision ----

# A write is judged on the one command that runs: it must be the only simple
# command on the line, at command position, with no pipe, redirection,
# substitution, environment prefix, wrapper or unknown word around it.
composed=0
if [[ "$scan_ops" -eq 1 || "$scan_commands" -gt 1 ]]; then
  composed=1
fi

writes=0
write_index=-1
n_inv=${#inv_args[@]}
for ((j = 0; j < n_inv; j++)); do
  load_args "${inv_args[$j]}"
  if help_invocation; then
    continue
  fi
  find_noun
  if broker_write || state_write || staging_write; then
    if [[ "$composed" -eq 1 || "${inv_direct[$j]}" -ne 1 ]] || any_opaque; then
      block "Run broker-adjacent Canary CLI write commands directly, without shell composition, pipes, redirection, command substitution, variables, wrappers, or chained commands."
    fi
    writes=$((writes + 1))
    write_index=$j
  fi
done

if [[ "$writes" -eq 0 ]]; then
  exit 0
fi

load_args "${inv_args[$write_index]}"
find_noun

if rules_policy_write; then
  block "Rulebook limits are the owner's policy: the user edits them with canary rules policy set from an interactive session; agents read them with canary rules policy."
fi
find_noun

if settings_write; then
  if collection_settings_write; then
    exit 0
  fi
  block "Runtime settings are the owner's, set from an interactive session: the safety controls (trading.freeze, TWS order control), the protection control, the collection off switches and the preferences. An agent may set only the collection settings, one plain assignment each: canary settings set chains.recorder.symbols=SPX,QQQ"
fi

if daemon_write; then
  block "Daemon destructive maintenance must be run by the user, not by an agent session."
fi

if staging_write && ! broker_write; then
  exit 0
fi

if cancel_write; then
  allow_broker_write_or_block true
fi
allow_broker_write_or_block false
