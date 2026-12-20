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
# reach_re also admits a name the shell assembles from a pattern: a `?` or a
# bracket class for a letter, a `*`, braces or commas between letters
# (`c?nary`, `{ca,}nary`). Such a word may expand to the name when a file of
# that name is in the current directory.
g="[][\\\\'\"*{},"$'\n'"]*"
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
if [[ ! "$command_line" =~ $reach_re && "$command_line" != *"\$'"* ]]; then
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
# on; `;`, `&`, `|`, newlines, parentheses and braces end a simple command
# even with no space around them; a redirection belongs to its simple command
# wherever it stands, so its operator and target leave the words around it
# one invocation (`canary 2>&1 order place`); `$(…)`, backticks, `${…}` and
# process substitutions are scanned as code, and their value is unknown. An
# ANSI-C string without escapes (`$'canary'`) is the literal text. Each simple command
# is then analysed (analyze_command): a `canary` at command position is a
# direct invocation; a `canary` anywhere else, inside a quoted payload or a
# here document, after a wrapper (`sudo -u USER`, `nice -n 5`, `xargs`,
# `timeout 5`) or inside `sh -c` / `eval` is an indirect one, and any write
# in an indirect invocation is refused. Quoted or escaped separators stay
# data, so `grep -n "retired\|ibkr" f` and a commit message carrying "; ibkr"
# do not run the retired name, and a path argument that ends in a name
# (`git -C /home/dev/ibkr status`) is not an invocation of it.
#
# A word whose value the hook cannot know ($VAR, $(…), ${…}, $'…' with
# escapes, a glob or brace pattern) carries the opaque marker. In an
# invocation of the CLI it matches every noun, verb and flag the gates look
# for, and a write that carries one is refused: a false block costs a retry,
# a false allow reaches a broker. An unquoted expansion, a glob and a brace
# pattern also carry the split marker: the shell may cut its
# value into several words, so in such an invocation it stands for unknown
# words (`canary rules policy${IFS}set …`), and a command word that is the
# name next to one (`canary${IFS}rules…`) invokes the name with unknown
# arguments. xargs and parallel add unknown words to the canary invocation
# they run, and with a replace string (-I {}) every word is unknown.
#
# Where the hook cannot know what runs, it assumes the worst for the CLI:
# - an unknown command word may be canary, and an unquoted one may carry
#   extra words (`$C $N place`, `$(which canary) order place`); a variable
#   assigned once on the line to a plain path of canary is canary;
# - after a wrapper every later word may be its command, so each canary,
#   shell, wrapper or unknown word there is judged as a command;
# - a program that is not a known data reader (python3 -c, node -e, awk,
#   osascript, find -exec, an alias definition, a shell reading a here
#   document or here-string) may run its arguments as code. Its argument
#   text, with quotes, backslashes, line continuations and punctuation
#   removed, is refused when it names canary and holds the words of a write
#   in any order (bag_write), and an argument that reads as a command line
#   is scanned as code. Known data readers (grep, git, echo, cp …) keep the
#   literal reading: a write spelled in their arguments is still refused,
#   and a word of unknown value there matches nothing.
#
# Out of reach by design: a name the line never spells, such as one built
# from variables (`ca${X}nary`), decoded at run time (base64 piped into a
# shell), or a glob that collapses several letters (`c*y`); no text there
# names the CLI.
opaque=$'\001'
split=$'\002'
# varmark follows a command word that is exactly one variable, then its name.
varmark=$'\003'
# The bytes that end a plain run in each quoting state.
pat_sq="'*"
pat_dq='[\"\\$`]*'
pat_un='[[:space:];&|<>(){}*?[#\'"'"'\"\\$`]*'
# One byte that a command name or an argument cannot contain.
pat_nonword="[!][[:alnum:]._/=:@%~^${opaque}${split}-]"
# An argument that may be a command line for the program that reads it.
code_re='[[:space:]();&|`$]'
bs_re='\\'
sep=$'\037'
scan_ops=0
scan_commands=0
retired=0
# work counts analysed commands and scanned strings: nesting multiplies them,
# and a hook that outlasts its time limit decides nothing.
work=0
inv_direct=()
inv_args=()
bag_texts=()
var_names=()
var_values=()
alias_names=()
alias_values=()

is_wrapper() {
  case "$1" in
  # [e]nv below matches that word; the brackets keep Anthropic's plugin
  # directory scan from reading it as an environment dump.
  command | builtin | exec | [e]nv | time | nohup | nice | ionice | stdbuf | sudo | doas | su | busybox | xargs | timeout | gtimeout | watch | caffeinate | setsid | chronic | unbuffer | flock | parallel | script | arch) return 0 ;;
  esac
  return 1
}

is_shell() {
  case "$1" in
  sh | bash | zsh | dash | ksh | mksh | fish | eval | source | .) return 0 ;;
  esac
  return 1
}

# is_data NAME is true for a program that reads its arguments as data and
# never runs them.
is_data() {
  case "$1" in
  : | echo | printf | cat | head | tail | less | wc | ls | cd | pwd | grep | egrep | fgrep | rg | ag | git | gh | jq | sort | uniq | diff | cmp | tr | cut | mkdir | touch | rm | cp | mv | ln | stat | basename | dirname | realpath | readlink | which | type | test | '[' | '[[' | true | false | tee) return 0 ;;
  esac
  return 1
}

# command_kind WORD... sets ckind to how the simple command reads a here
# document or here-string: code (a shell, a wrapper or an unknown command
# word), data (a data reader) or other (any other program).
ckind=data
command_kind() {
  local x
  ckind=data
  for x in "$@"; do
    case "$x" in
    if | then | else | elif | do | while | until | '!' | coproc) continue ;;
    esac
    if [[ "$x" =~ ^[[:alpha:]_][[:alnum:]_]*\+?= ]]; then
      continue
    fi
    x="${x%%"$varmark"*}"
    base_of "${x#=}"
    if is_shell "$base" || is_wrapper "$base" || [[ "$base" == *"$opaque"* ]]; then
      ckind=code
    elif ! is_data "$base"; then
      ckind=other
    fi
    return 0
  done
}

# note_assignment WORD DEPTH PERSIST reads NAME=VALUE. A value that names the
# CLI is text a later command may run: it is weighed like a payload, and one
# with several words stands for an invocation that more words may follow
# (`R="canary rules policy"; $R set …`). An assignment-only command keeps the
# value for resolve_var.
note_assignment() {
  local w="$1" depth="$2" name value k m
  name="${w%%=*}"
  value="${w#*=}"
  if [[ "$value" =~ $reach_re ]]; then
    bag_texts+=("$value")
    if [[ "$value" =~ [[:space:]] ]]; then
      split_word "$value"
      m=${#split_parts[@]}
      for ((k = 0; k < m; k++)); do
        if [[ "${split_parts[$k]}" == canary || "${split_parts[$k]}" == */canary ]]; then
          record_invocation 0 ${split_parts[@]+"${split_parts[@]:$((k + 1))}"} "$opaque" "$opaque" "$opaque"
        fi
      done
    fi
  fi
  if [[ "$3" -eq 1 && "$name" != *+ ]]; then
    var_names+=("$name")
    var_values+=("$value")
  fi
}

# resolve_var NAME sets rv to the value of a variable the line assigns
# exactly once, as a plain assignment, and never names otherwise (no `for`,
# `read` or `export` of it); otherwise rv is empty.
rv=''
resolve_var() {
  local name="$1" k re
  rv=''
  re="(^|[^[:alnum:]_\$\{])${name}[^[:alnum:]_](.*[^[:alnum:]_\$\{])?${name}([^[:alnum:]_]|$)"
  if [[ "$command_line" =~ $re ]]; then
    return 0
  fi
  for ((k = 0; k < ${#var_names[@]}; k++)); do
    if [[ "${var_names[$k]}" == "$name" ]]; then
      rv="${var_values[$k]}"
    fi
  done
  if [[ "$rv" == *["$opaque$split"]* || "$rv" =~ [[:space:]*?[] ]]; then
    rv=''
  fi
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
  work=$((work + 1))
  if [[ "$depth" -gt 8 || "$work" -gt 6000 ]]; then
    block "This command nests substitutions, shells or wrappers too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands."
  fi
  local -a w=("$@")
  local n=${#w[@]} i=0 prefixed=0 first k t var=''
  # Reserved words that open a command list leave the command position open.
  while [[ "$i" -lt "$n" ]]; do
    case "${w[$i]}" in
    if | then | else | elif | do | while | until | '!' | coproc) i=$((i + 1)) ;;
    *) break ;;
    esac
  done
  while [[ "$i" -lt "$n" && "${w[$i]}" =~ ^[[:alpha:]_][[:alnum:]_]*\+?= ]]; do
    i=$((i + 1))
    prefixed=1
  done
  # An assignment-only command sets its variables for the commands after it.
  for ((k = 0; k < i; k++)); do
    if [[ "${w[$k]}" =~ ^[[:alpha:]_][[:alnum:]_]*\+?= ]]; then
      note_assignment "${w[$k]}" "$depth" "$((i >= n ? 1 : 0))"
    fi
  done
  if [[ "$i" -ge "$n" ]]; then
    return 0
  fi
  # zsh expands `=name` to the path of name.
  first="${w[$i]#=}"
  if [[ "$first" == *"$varmark"* ]]; then
    var="${first##*"$varmark"}"
    first="${first%%"$varmark"*}"
  fi
  base_of "$first"
  local name="$base" lit="$first" before='' after='' maybe_canary=0
  # A command word with an unknown part may still be a name: the text around
  # the unknown part (`ibkr${IFS}status`, `canary"$X"`, `c?nary`).
  if [[ "$first" == *"$opaque"* && "${#first}" -le 256 ]]; then
    lit="${first//"$opaque"/}"
    lit="${lit//"$split"/}"
    lit="${lit//[*?]/}"
    before="${first%%"$opaque"*}"
    after="${first##*"$opaque"}"
    after="${after#"$split"}"
  fi
  base_of "$lit"
  local guess_lit="$base"
  base_of "$before"
  for t in "$name" "$guess_lit" "$base" "$after"; do
    if [[ "$t" == ibkr ]]; then
      retired=1
    elif [[ "$t" == canary ]]; then
      maybe_canary=1
    fi
  done
  # An alias that names the CLI runs its value with the words after it.
  if [[ "$name" == alias ]]; then
    for ((k = i + 1; k < n; k++)); do
      if [[ "${w[$k]}" == *=* && "${w[$k]#*=}" =~ $reach_re ]]; then
        alias_names+=("${w[$k]%%=*}")
        alias_values+=("${w[$k]#*=}")
      fi
    done
  fi
  for ((k = 0; k < ${#alias_names[@]}; k++)); do
    if [[ "$name" == "${alias_names[$k]}" ]]; then
      split_word "${alias_values[$k]}"
      analyze_command "$((depth + 1))" ${split_parts[@]+"${split_parts[@]}"} ${w[@]+"${w[@]:$((i + 1))}"}
    fi
  done
  local data=0
  if is_data "$name"; then
    data=1
  fi
  # A wrapper's options may take values (`sudo -u USER`, `nice -n 5`), so any
  # later word may be its command. A canary, shell, wrapper or unknown word
  # there is judged as a command; a data reader there is the command.
  if is_wrapper "$name"; then
    local cands=0
    for ((k = i + 1; k < n; k++)); do
      t="${w[$k]#=}"
      base_of "$t"
      if [[ "$base" == ibkr ]]; then
        retired=1
      fi
      if [[ "$t" == -* && "$t" != *"$opaque"* ]]; then
        continue
      fi
      if is_wrapper "$base"; then
        analyze_command "$((depth + 1))" "${w[@]:$k}"
        break
      fi
      if is_shell "$base"; then
        # A shell reads every later argument as code: one look covers them.
        analyze_command "$((depth + 1))" "${w[@]:$k}"
        break
      elif [[ "$base" == canary || "$base" == *"$opaque"* ]]; then
        cands=$((cands + 1))
        if [[ "$cands" -gt 8 ]]; then
          record_invocation 0 "$opaque"
          break
        fi
        analyze_command "$((depth + 1))" "${w[@]:$k}"
      elif is_data "$base"; then
        break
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
    base_of "$before"
    if [[ "$base" == canary || "$after" == canary ]]; then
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
  # A command word of unknown value may be canary, and an unquoted one may
  # carry words of its own (`$C $N place`), unless it is a variable this line
  # sets to a plain canary path (B=~/.local/bin/canary; $B orders open).
  if [[ "$name" == *"$opaque"* || "$maybe_canary" -eq 1 ]]; then
    widen ${w[@]+"${w[@]:$((i + 1))}"}
    rv=''
    if [[ -n "$var" ]]; then
      resolve_var "$var"
    fi
    base_of "$rv"
    if [[ -n "$rv" && "$base" == canary ]]; then
      record_invocation 0 ${wide[@]+"${wide[@]}"}
      return 0
    elif [[ "$first" == *"$split"* ]]; then
      record_invocation 0 "$opaque" "$opaque" "$opaque" ${wide[@]+"${wide[@]}"}
    else
      record_invocation 0 ${wide[@]+"${wide[@]}"}
    fi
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
  # A program that is not a data reader may run its arguments as code: their
  # text is weighed as a whole (bag_write), and one that reads as a command
  # line is scanned as one (`env -S "…"`, `ssh host "…"`, `os.system("…")`).
  # That scan is a guess at text that may be another language, so glob and
  # brace bytes in it stay literal (`{"canary": "status"}`).
  if [[ "$data" -eq 0 ]]; then
    local joined=''
    for ((k = i + 1; k < n; k++)); do
      joined+=" ${w[$k]}"
    done
    if [[ "$joined" =~ $reach_re ]]; then
      bag_texts+=("$joined")
    fi
    if ! is_shell "$name"; then
      for ((k = i; k < n; k++)); do
        if [[ "${w[$k]}" =~ $reach_re && "${w[$k]}" =~ $code_re ]]; then
          scan_string "${w[$k]}" "$((depth + 1))" 1
        fi
      done
    fi
  fi
  # Anything else may still run canary: a wrapper (`sudo -u USER canary …`,
  # `xargs canary …`), or a quoted payload another program runs (`python3 -c
  # "…canary …"`). Every canary part among the words starts an indirect
  # invocation of the parts after it. In a data reader's arguments a word of
  # unknown value is a placeholder that matches nothing (`cp
  # ~/.local/bin/canary "$DEST"` is not a write); for any other program it
  # may be any word, and find's `{}` is a path it substitutes.
  local -a parts=()
  for ((k = i; k < n; k++)); do
    t="${w[$k]}"
    if [[ "$t" == *canary* ]]; then
      split_word "$t"
      for t in ${split_parts[@]+"${split_parts[@]}"}; do
        if [[ "$data" -eq 1 && "$t" == *"$opaque"* ]]; then
          t='?'
        fi
        parts+=("$t")
      done
    elif [[ "$data" -eq 0 && ("$t" == '{}' || "$t" == "{$opaque$split}$opaque$split") ]]; then
      parts+=("$opaque")
    elif [[ "$data" -eq 1 && "$t" == *"$opaque"* ]]; then
      parts+=('?')
    else
      parts+=("$t")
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
  local -a words=() hd_delim=() hd_quoted=() hd_tabs=() hd_code=() hs_texts=()
  local word='' has_word=0 quoted=0 state='' ch nx rest run parens=0 n=${#sl}
  local hd_dash=0 hd_start=0 line_code=0 redir_expect=0 redir_kind='' word_var='' ansi_from=0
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
        ansi_value "${sl:$ansi_from:$((sp - 1 - ansi_from))}"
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
      # A glob may match several files, or none.
      if [[ "$guess" -eq 1 ]]; then
        word+="$ch"
      else
        word+="$ch$opaque$split"
      fi
      has_word=1
      ;;
    '[')
      peek
      if [[ "$guess" -eq 1 || "$nx" == ']' ]]; then
        word+='['
      elif [[ ("$word" == '' || "$word" == '[') && "$has_word" -eq 0 && ("$nx" == [[:space:]] || "$nx" == '[') ]]; then
        # The test command `[` or `[[`.
        word+='['
      else
        word+="[$opaque"
      fi
      has_word=1
      ;;
    '{' | '}')
      # A brace inside a word is brace expansion (`{place,}`), which may
      # make several words; a brace that stands alone opens or closes a
      # command group.
      peek
      if [[ -z "$word" && "$has_word" -eq 0 && ("$ch" == '}' || -z "$nx" || "$nx" == [[:space:]]) ]]; then
        end_command
      elif [[ "$guess" -eq 1 ]]; then
        word+="$ch"
        has_word=1
      else
        word+="$ch$opaque$split"
        has_word=1
      fi
      ;;
    '<' | '>')
      redirect_operator
      ;;
    '&')
      peek
      if [[ "$nx" == '>' ]]; then
        redirect_operator
      else
        end_command
      fi
      ;;
    $'\n' | ';' | '|' | '(' | ')')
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
  ch=''
  finish_command
}

# ansi_value TEXT appends the value of an ANSI-C string ($'TEXT') to the word.
# Without a backslash the text is the value. With one, printf decodes the
# escapes and never runs the text; the value is kept as a guess for the name
# checks and the word stays unknown, since a shell may decode it differently.
ansi_value() {
  local text="$1" decoded=''
  quoted=1
  has_word=1
  word_var=''
  if [[ ! "$text" =~ $bs_re ]]; then
    word+="$text"
    return 0
  fi
  if [[ "${#text}" -le 256 ]]; then
    printf -v decoded '%b' "$text" 2>/dev/null || decoded=''
    word+="$decoded"
  fi
  word+="$opaque"
}

# redirect_operator runs on `<`, `>` or `&>` in scan_until. A redirection is
# part of its simple command: an fd number before the operator and the
# target after it are not words of the command. `<(…)` and `>(…)` are code,
# `<<` and `<<-` open a here document, and `<<<` passes a here-string.
redirect_operator() {
  scan_ops=1
  if [[ "$quoted" -eq 0 && "$word" =~ ^[0-9]+$ ]]; then
    word=''
    has_word=0
  else
    push_word
  fi
  peek
  if [[ "$ch" != '&' && "$nx" == '(' ]]; then
    sp=$((sp + 1))
    scan_until ')' "$((depth + 1))"
    word+="$opaque"
    has_word=1
    return 0
  fi
  redir_kind=file
  case "$ch" in
  '<')
    if [[ "$nx" == '<' ]]; then
      sp=$((sp + 1))
      peek
      if [[ "$nx" == '<' ]]; then
        sp=$((sp + 1))
        redir_kind=string
      else
        hd_dash=0
        if [[ "$nx" == '-' ]]; then
          sp=$((sp + 1))
          hd_dash=1
        fi
        redir_kind=heredoc
      fi
    elif [[ "$nx" == '&' || "$nx" == '>' ]]; then
      sp=$((sp + 1))
    fi
    ;;
  '>')
    if [[ "$nx" == '>' || "$nx" == '&' || "$nx" == '|' ]]; then
      sp=$((sp + 1))
    fi
    ;;
  '&')
    sp=$((sp + 1))
    peek
    if [[ "$nx" == '>' ]]; then
      sp=$((sp + 1))
    fi
    ;;
  esac
  redir_expect=1
}

# end_command runs on an operator byte ch in scan_until: it ends the simple
# command, and after a newline reads the bodies of the here documents that
# line opened.
end_command() {
  scan_ops=1
  finish_command
  if [[ "$ch" == $'\n' ]]; then
    if [[ "${#hd_delim[@]}" -gt 0 ]]; then
      heredoc_bodies
    fi
    line_code=0
  fi
}

# finish_command ends the word and the simple command scan_until is
# building, analyses the command, and settles how its here documents and
# here-strings are read: by the command itself, or by a program it pipes to.
finish_command() {
  push_word
  redir_expect=0
  local kind=data k t
  if [[ "${#words[@]}" -gt 0 ]]; then
    if [[ "$depth" -eq 0 ]]; then
      scan_commands=$((scan_commands + 1))
    fi
    analyze_command "$depth" "${words[@]}"
    command_kind "${words[@]}"
    kind="$ckind"
  fi
  if [[ "$kind" == code ]]; then
    line_code=1
  fi
  if [[ "$ch" == '|' && "$kind" == data ]]; then
    kind=other
  fi
  for ((k = hd_start; k < ${#hd_delim[@]}; k++)); do
    hd_code[$k]="$kind"
  done
  hd_start=${#hd_delim[@]}
  for t in ${hs_texts[@]+"${hs_texts[@]}"}; do
    payload_text "$kind" "$t"
  done
  hs_texts=()
  words=()
}

# payload_text KIND TEXT judges text a command reads (a here-string): a
# write spelled in it is refused, a program that is not a data reader may run
# it, and a shell runs it.
payload_text() {
  local kind="$1" text="$2"
  if [[ "$text" =~ $reach_re ]]; then
    analyze_command "$((depth + 1))" : "$text"
    if [[ "$kind" != data ]]; then
      bag_texts+=("$text")
    fi
  fi
  if [[ "$kind" == code ]]; then
    scan_string "$text" "$((depth + 1))"
  fi
}

# push_word ends the word scan_until is building. The word after a
# redirection operator is its target, not a word of the command; the target
# of `<<` is a here document's delimiter.
push_word() {
  if [[ -n "$word" || "$has_word" -eq 1 ]]; then
    if [[ "$redir_expect" -eq 1 ]]; then
      redir_expect=0
      case "$redir_kind" in
      heredoc)
        hd_delim+=("$word")
        hd_quoted+=("$quoted")
        hd_tabs+=("$hd_dash")
        hd_code+=(data)
        ;;
      string)
        hs_texts+=("$word")
        ;;
      esac
    else
      if [[ -n "$word_var" && "${#words[@]}" -eq 0 && ("$word" == "$opaque$split" || "$word" == "$opaque") ]]; then
        word+="$varmark$word_var"
      fi
      words+=("$word")
    fi
  fi
  word=''
  has_word=0
  quoted=0
  word_var=''
}

# heredoc_bodies runs after the newline that ends a line with here-document
# operators and consumes their bodies. A body is text a program reads: a
# write spelled on one of its lines is refused, line continuations joined. A
# program that is not a data reader may run the whole body, and a shell, a
# wrapper or anything a line pipes into a shell runs it as code; a body whose
# delimiter is unquoted expands substitutions, which are scanned as code too.
heredoc_bodies() {
  local k line delim body acc kind body_rest="${sl:$sp}"
  for ((k = 0; k < ${#hd_delim[@]}; k++)); do
    delim="${hd_delim[$k]}"
    kind="${hd_code[$k]}"
    if [[ "$line_code" -eq 1 ]]; then
      kind=code
    fi
    body=''
    acc=''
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
      body+="$line"$'\n'
      if [[ -n "$line" && "${line:$((${#line} - 1))}" == '\' ]]; then
        acc+="${line:0:$((${#line} - 1))}"
        continue
      fi
      heredoc_line "$acc$line" "$k" "$kind"
      acc=''
    done
    if [[ -n "$acc" ]]; then
      heredoc_line "$acc" "$k" "$kind"
    fi
    if [[ "$kind" != data && "$body" =~ $reach_re ]]; then
      bag_texts+=("$body")
    fi
    if [[ "$kind" == code ]]; then
      scan_string "$body" "$((depth + 1))"
    fi
  done
  hd_delim=()
  hd_quoted=()
  hd_tabs=()
  hd_code=()
  hd_start=0
}

# heredoc_line LINE INDEX KIND judges one (joined) line of a here document.
heredoc_line() {
  local line="$1" k="$2" kind="$3" stripped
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
  if [[ "$kind" != code && "${hd_quoted[$k]}" -eq 0 && ("$line" == *'$('* || "$line" == *'`'*) ]]; then
    scan_string "$line" "$((depth + 1))"
  fi
}

# scan_dollar DEPTH handles the byte after `$` in the caller's word: a
# substitution or `${…}` is scanned as code, and the word turns opaque.
scan_dollar() {
  local depth="$1" quoted="${2:-}" nx start
  peek
  if [[ -n "$quoted" && "$nx" == ["'\""] ]]; then
    word+='$'
    word_var=''
    return 0
  fi
  case "$nx" in
  '(')
    sp=$((sp + 1))
    scan_ops=1
    scan_until ')' "$((depth + 1))"
    word+="$opaque"
    word_var=''
    ;;
  '{')
    sp=$((sp + 1))
    start=$sp
    scan_until '}' "$((depth + 1))"
    word+="$opaque"
    # "${a[@]}" and "${@}" are several words even when quoted.
    if [[ -n "$quoted" && "${sl:$start:$((sp - start))}" == *@* ]]; then
      word+="$split"
    fi
    word_var=''
    ;;
  "'")
    # Decoded or not, an ANSI-C string is a spelling no plain command needs,
    # so a write that uses one is not run directly.
    sp=$((sp + 1))
    scan_ops=1
    state=ansi
    ansi_from=$sp
    word_var=''
    ;;
  '"')
    sp=$((sp + 1))
    state='"'
    word_var=''
    ;;
  [[:alnum:]_@*#?\$!-])
    start=$sp
    sp=$((sp + 1))
    if [[ "$nx" == [[:alnum:]_] ]]; then
      peek
      while [[ "$nx" == [[:alnum:]_] ]]; do
        sp=$((sp + 1))
        peek
      done
    fi
    if [[ -z "$word" && "${sl:$start:1}" == [[:alpha:]_] ]]; then
      word_var="${sl:$start:$((sp - start))}"
    else
      word_var=''
    fi
    word+="$opaque"
    # "$@" is several words even when quoted.
    if [[ -n "$quoted" && "${sl:$start:1}" == @ ]]; then
      word+="$split"
    fi
    ;;
  *)
    word+='$'
    word_var=''
    ;;
  esac
}

# scan_string STRING DEPTH [GUESS] scans another line (a `sh -c` payload);
# GUESS 1 marks text that may not be shell at all.
guess=0
scan_string() {
  local sl="$1" sp=0 ck='' cb=-1024 guess="${3:-0}"
  if [[ ! "$1" =~ $reach_re && "$1" != *'$'* && "$1" != *'\'* ]]; then
    return 0
  fi
  work=$((work + 1))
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

if [[ "${#inv_args[@]}" -eq 0 && "${#bag_texts[@]}" -eq 0 ]]; then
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

# noun_is ALT... tests the noun. In bag mode (bag_write) the words have no
# order and any of them may be the noun.
bag=0
noun_is() {
  local a
  if [[ "$bag" -eq 1 ]]; then
    for a in ${args[@]+"${args[@]}"}; do
      if is "$a" "$@"; then
        return 0
      fi
    done
    return 1
  fi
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
      for ((j = (bag ? 0 : i + 1); j < n; j++)); do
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

# bag_write TEXT is true when text another program may run names canary and
# holds the words of a write in any order. Quotes, backslashes and line
# continuations are removed and every other byte that cannot be in a word
# separates words, so `["canary", "order", "place"]`, `c'a'nary` and
# `can\<newline>ary` all read as the words. The text is cut both with its
# continuations joined and with them as separators. Only the words the write
# checks read are kept (keep this list in step with broker_write,
# state_write and staging_write).
bag_write() {
  local text="$1" joined='' l norm a found=0 r=1
  local -a toks=()
  while IFS= read -r l; do
    if [[ -n "$l" && "${l:$((${#l} - 1))}" == '\' ]]; then
      joined+="${l:0:$((${#l} - 1))}"
    else
      joined+="$l"$'\n'
    fi
  done <<<"$text"
  norm="$(tr -d "\\\\'\"\`" <<<"$joined$text" | tr -c 'A-Za-z0-9._/-' ' ')"
  read -r -a toks <<<"$norm" || true
  args=()
  for a in ${toks[@]+"${toks[@]}"}; do
    case "$a" in
    canary | */canary) found=1 ;;
    proposals | preview | submit | submit-bundle | ignore | request-stop | reduce | opportunities | exercise | strategies | open | close | add | order | place | modify | cancel | tws-cancel | tws-modify | transmit | staging | on | off | clear | settings | [s]et | rules | policy | reset | daemon | purge | wipe | -submit | --submit) args+=("$a") ;;
    esac
  done
  if [[ "$found" -eq 0 ]]; then
    return 1
  fi
  bag=1
  noun_at=-1
  if broker_write || state_write || staging_write; then
    r=0
  fi
  bag=0
  return "$r"
}

for t in ${bag_texts[@]+"${bag_texts[@]}"}; do
  if bag_write "$t"; then
    block "Text that another program or a shell may run names the Canary CLI and a write command. Run Canary write commands directly, as a plain command."
  fi
done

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
