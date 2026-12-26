#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# check-no-account-data.sh — fail the pre-commit gate when tracked/staged
# files or outgoing commit messages carry real IBKR account data. File
# checks use the git index (tracked + staged-for-add files); message checks
# cover every HEAD ancestor not already reachable from origin refs:
#   1. No HTML at the repo root and 2. no scratch-page names (*lab*.html,
#      *scratch*) — scratch pages and screenshots are the historical leak.
#   3. No IBKR account IDs (U / DU followed by 6-9 digits) anywhere,
#      including Go files and binary blobs. Only conspicuous synthetic
#      placeholders are allowlisted.
#   4. No compiled executables.
#   5. No current holdings and 6. no money figures of the live book (net
#      liquidation value, cash balances), matched against denylists derived
#      at run time from private local data and never committed.
#   7. No terms of the owner's private projects (their documents, requirement
#      IDs and decision labels), matched against a term list kept outside
#      the repository; the list is private so the terms stay unpublished.
set -eu

# Byte-wise grep: the locale-aware path is ~5x slower over the docs tree.
LC_ALL=C
export LC_ALL
# The money check reads hunk headers; the caller's diff options stay out.
unset GIT_DIFF_OPTS

cd "$(dirname "$0")/.."

self=scripts/check-no-account-data.sh
status=0

# Scratch files hold live figures and holdings: private to this user, and
# removed however the gate ends.
umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/check-no-account-data.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM

# Commit bodies travel with the first push, before hosted CI can stop a
# release. Keep their text private: the record prefix below contains only a
# verified SHA and message line, and every diagnostic discards the content.
# With no origin refs every local commit is unpublished; an unborn index
# has no messages yet. Do not exempt ancestors just because HEAD is clean.
messages=
if git rev-parse --verify HEAD >/dev/null 2>&1; then
	outgoing=$(git rev-list HEAD --not --remotes=origin 2>/dev/null) || {
		echo "check-no-account-data: outgoing commit enumeration failed; the message check did not run" >&2
		exit 1
	}
	messages=$(for commit in $outgoing; do
		message=$(git show -s --format=%B "$commit" 2>/dev/null) || {
			echo "check-no-account-data: cannot read outgoing commit $commit; the message check did not run" >&2
			exit 1
		}
		printf '%s\n' "$message" | awk -v sha="$commit" '{ printf "commit %s:%d:%s\n", sha, NR, $0 }'
	done) || exit 1
fi

# Index contents: the gate judges what is staged, whatever the working
# tree holds (a file edited or removed since `git add` is committed as staged).
files=$(git ls-files --cached)

# 1) HTML at repo root.
root_html=$(printf '%s\n' "$files" | grep -E '^[^/]+\.html$' || true)
if [ -n "$root_html" ]; then
  echo "check-no-account-data: HTML file(s) at repo root — scratch pages stay untracked, real pages live under docs/ or web/:" >&2
  printf '  %s\n' $root_html >&2
  status=1
fi

# 2) Scratch-page names anywhere in the tree.
scratch=$(printf '%s\n' "$files" | grep -iE '(^|/)[^/]*lab[^/]*\.html$|scratch' || true)
if [ -n "$scratch" ]; then
  echo "check-no-account-data: scratch-page filename(s) tracked (*lab*.html / *scratch*):" >&2
  printf '  %s\n' $scratch >&2
  status=1
fi

# 3) Account IDs anywhere in the index. Keep both grep stages in text mode:
# binary match boundaries can include NUL bytes, which GNU grep otherwise hides.
id_re='(^|[^[:alnum:]_])D?U[0-9]{6,9}([^[:alnum:]]|$)'
# Repdigit IDs join the sequence dummies: a real account never reads as
# several distinct accounts at once.
allow_re='D?U1234567|D?U7654321|DU123456|DU0000000|D?U1111111|D?U2222222|D?U6666666|D?U9999999'
# One line per match, "path<TAB>match": -z keeps a path with spaces or
# quotes whole and unquoted, so no file is skipped for its name. A match
# from a binary file may carry NUL bytes of its own, which become tabs too.
id_hits=$(git grep --cached -zaoiE "$id_re" -- ":!$self" | tr '\000' '\t' |
	awk -F'\t' -v allow="^($allow_re)\$" '{
		path = $1
		id = toupper(substr($0, length(path) + 2))
		if (!match(id, /D?U[0-9][0-9][0-9][0-9][0-9][0-9][0-9]*/)) next
		id = substr(id, RSTART, RLENGTH)
		if (id ~ allow) next
		if (!(path in n)) order[++files] = path
		n[path]++
	} END { for (i = 1; i <= files; i++) printf "%s\t%d\n", order[i], n[order[i]] }' || true)
if [ -n "$id_hits" ]; then
	printf '%s\n' "$id_hits" | while IFS="$(printf '\t')" read -r f count; do
		echo "check-no-account-data: $f contains $count non-placeholder IBKR account ID occurrence(s)" >&2
		echo "                       real IDs must never be committed; use the U1234567 / DU1234567 placeholders" >&2
	done
	status=1
fi

# The same account-ID boundary and placeholder allowlist apply to each
# outgoing message line. Never print its subject, body or matched ID.
message_id_hits=$(printf '%s\n' "$messages" | grep -Ei "$id_re" | while IFS= read -r record; do
	commit=${record%%:*}
	rest=${record#*:}
	line=${rest%%:*}
	content=${rest#*:}
	ids=$(printf '%s\n' "$content" | grep -aoiE "$id_re" | grep -aoiE 'D?U[0-9]{6,9}' |
		tr '[:lower:]' '[:upper:]' | grep -vxE "$allow_re" || true)
	if [ -n "$ids" ]; then
		printf 'check-no-account-data: %s contains a non-placeholder IBKR account ID on line %s\n' "$commit" "$line"
	fi
done)
if [ -n "$message_id_hits" ]; then
	printf '%s\n' "$message_id_hits" >&2
	status=1
fi

# 4) No compiled executables in the index (Mach-O / ELF magic). A stray
#    `go build` or test binary must never land in git; PNGs, WebPs, fonts
#    and other checked-in assets pass — only executable container magic
#    fails. Size-gated so the magic sniff touches a handful of staged
#    blobs; one cat-file sizes them all.
bins=$(git ls-files --cached -s | awk -F'\t' '{ split($1, m, " ") } m[1] ~ /^100/ { print m[2], $2 }' |
	git cat-file --batch-check='%(objectsize) %(objectname) %(rest)' |
	awk '$1 > 65536 { sub(/^[0-9]+ /, ""); print }' | while read -r blob f; do
	case $(git cat-file blob "$blob" | od -An -N4 -tx1 | tr -d ' \n') in
	(cffaedfe | cefaedfe | feedface | feedfacf | cafebabe | bebafeca | 7f454c46) printf '%s\n' "$f" ;;
	esac
done)
if [ -n "$bins" ]; then
	echo "check-no-account-data: compiled executable(s) tracked — build outputs stay untracked:" >&2
	printf '  %s\n' $bins >&2
	status=1
fi


# 5) No current holdings. The denylist never enters the repo, not even
#    hashed: the ticker space is small enough to brute-force. It is the
#    running daemon's positions, option roots and underlyings included, read
#    through internal/cmd/account-data, which asks the daemon over its socket and
#    never starts one. Nothing here opens daemon.db: the daemon holds it
#    exclusively and an outside SQLite opener is refused. A private copy cached outside
#    the repo stands in when no daemon or broker data is reachable. With
#    neither a store nor the copy (CI, contributor machines) the check skips
#    with a notice; a store with neither fails instead: the owner's machine
#    never skips silently.
home=${HOME:-/nonexistent}
state=${XDG_STATE_HOME:-$home/.local/state}/ibkr/daemon.db
cache=${XDG_CACHE_HOME:-$home/.cache}/ibkr/holdings-denylist
ticker_re='[A-Z][A-Z0-9]*([.][A-Z0-9]+)?'
tilde() { case $1 in "$home"/*) printf '~/%s' "${1#"$home"/}" ;; *) printf '%s' "$1" ;; esac; }
held= asof= source= why= unreadable= rows= reached= flat=
if [ ! -e "$state" ]; then
	why="no daemon store at $(tilde "$state")"
elif ! command -v go >/dev/null 2>&1; then
	why="no go to run internal/cmd/account-data"
elif rows=$(cd "$(git rev-parse --show-toplevel)" && go run ./internal/cmd/account-data 2>/dev/null); then
	reached=1
else
	why="no daemon reachable"
fi
if [ -n "$reached" ]; then
	line=$(printf '%s\n' "$rows" | grep '^holdings|' | sed -n 1p || true)
	if [ "${line#holdings|available|}" != "$line" ]; then
		asof=${line#holdings|available|}
		held=$(printf '%s\n' "$rows" | sed -n 's/^held|//p' | grep -xE "$ticker_re" | sort -u || true)
		if [ -n "$held" ]; then
			source="the running daemon"
			(umask 077 && mkdir -p "${cache%/*}" && printf '# as of %s\n%s\n' "$asof" "$held" >"$cache.$$" &&
				mv -f "$cache.$$" "$cache") 2>/dev/null || rm -f "$cache.$$"
		else
			flat=1
		fi
	else
		why="the daemon has no broker data: ${line#holdings|unavailable|}"
	fi
fi
if [ -z "$source" ] && [ -n "$why" ] && [ -f "$cache" ]; then
	held=$(grep -xE "$ticker_re" "$cache" | sort -u || true)
	asof=$(sed -n 's/^# as of //p' "$cache")
	[ -z "$held" ] || source="the private cache ($why)"
fi
[ -n "$source" ] || [ -n "$flat" ] || [ ! -e "$state" ] || unreadable=1

# Single letters, Canary's own market instruments (pkg/ibkr/symbols.go) and
# tickers that are also its vocabulary (broker and venues, contract types,
# order terms, date layouts, acronyms) match the product's own text; a
# holding among them is counted, not checked. Public reference lists name
# every S&P 500 member by construction and stay out of scope by path.
unchecked='VIX VVIX VIX3M SPX NDX RUT DJI DJX DXY SPY QQQ IWM DIA GLD TLT HYG SMH XLK XLF XLI XLE XLV
XLY XLP XLU XLB XLRE IBIT IBKR CBOE CME ICE OPT CASH LMT DAY DTE DD ET PATH KEY CI ON AI UI'
public_lists=':!internal/breadth/spx/members_data.go :!internal/breadth/spx/sectors_data.go
:!internal/daemon/market_tape_leaders.go :!internal/daemon/markettape/leaders.go'
# Released CHANGELOG sections (and their archived pre-v4 counterpart) are
# published record (tags and GitHub releases); only sections above the first
# verified release tag are checked.
released_cut() {
	git show ":$1" 2>/dev/null | awk '/^## v[0-9]/ { print NR, $2 }' | while read -r n v; do
		if git rev-parse -q --verify "refs/tags/$v" >/dev/null; then echo "$n" && break; fi
	done
}
cut=$(released_cut CHANGELOG.md)
archive_cut=$(released_cut docs/reference/changelog-archive.md)
if [ -n "$source" ]; then
	checked=$(printf '%s\n' "$held" | grep -vxF "$(printf '%s\n' $unchecked)" | grep -xE '..+' || true)
	skipped=$(($(printf '%s\n' "$held" | grep -c .) - $(printf '%s\n' "$checked" | grep -c . || true)))
	raw=
	if [ -n "$checked" ]; then
		raw=$(printf '%s\n' "$checked" | git grep --cached -I -n -w -F -f - -- . $public_lists) || [ $? -eq 1 ] || {
			echo "check-no-account-data: git grep failed; the holdings check did not run" >&2
			status=1
		}
		if [ -n "$messages" ]; then
			printf '%s\n' "$checked" >"$work/checked"
			message_hits=$(printf '%s\n' "$messages" | grep -w -F -f "$work/checked") || [ $? -eq 1 ] || {
				echo "check-no-account-data: message grep failed; the holdings check did not run" >&2
				status=1
			}
			raw=$(printf '%s\n%s\n' "$raw" "$message_hits")
		fi
	fi
	# Only path and line leave the script: gate output travels into commit
	# messages, reports and CI logs, so the ticker is withheld.
	hits=$(printf '%s\n' "$raw" | awk -F: -v cut="${cut:-0}" -v acut="${archive_cut:-0}" \
		'NF > 2 && !($1 == "CHANGELOG.md" && cut > 0 && $2 >= cut) && !($1 == "docs/reference/changelog-archive.md" && acut > 0 && $2 >= acut) { l[$1] = l[$1] (l[$1] == "" ? "" : ",") $2 }
		END { for (f in l) print "check-no-account-data: " f " names a current holding on line(s) " l[f] }' | sort)
	if [ -n "$hits" ]; then
		printf '%s\n' "$hits" >&2
		echo "                       real holdings must never be committed; use a synthetic ticker such as SYNTH" >&2
		status=1
	fi
	echo "check-no-account-data: holdings checked against $source, positions as of ${asof:-unknown}"
	[ "$skipped" -eq 0 ] || echo "check-no-account-data: $skipped held ticker(s) not checked: single letters, Canary instruments or vocabulary"
elif [ -n "$flat" ]; then
	echo "check-no-account-data: the running daemon reports no current holdings, positions as of ${asof:-unknown}"
elif [ -n "$unreadable" ]; then
	echo "check-no-account-data: $why and no private cache at $(tilde "$cache");" >&2
	echo "                       a machine with a daemon store never skips the holdings check" >&2
	status=1
elif [ -n "$why" ]; then
	echo "check-no-account-data: holdings check SKIPPED — no private holdings data ($why, no cache at $(tilde "$cache"));" >&2
	echo "                       expected on CI and contributor machines" >&2
fi

# A path marked -diff is skipped by every text search above and below
# (git grep -I): holdings, money figures and private terms would all pass
# unread. No tracked path carries the attribute; one that does fails here.
# The staged .gitattributes decides, as it does for the commit.
hidden=$(git ls-files | git check-attr --cached --stdin diff | sed -n 's/: diff: unset$//p')
if [ -n "$hidden" ]; then
	printf '%s\n' "$hidden" | sed 's/^/check-no-account-data: /; s/$/ is marked -diff, so the holdings, money and private terms checks cannot read it/' >&2
	status=1
fi

# 6) No money figures of the live book: the net liquidation value of each
#    live account and its cash and settled cash per currency, read from the
#    running daemon with the holdings and kept nowhere else. Without a store
#    (CI) the check is silent; without a reachable daemon, broker data or a
#    live account it skips loudly; an answer it cannot read, or a live
#    account without an NLV, fails it. A figure of four or more significant
#    digits is matched in whole units, grouped by ",", ".", "_" or not at all, cents optional.
#    Authors round, and the book moves before they commit, so on lines not
#    yet on origin/main every multiple of 100 within 2% of a figure counts
#    too, also as 12.3k and 123k. A published line is judged on whole units
#    only, so that neither a market move nor a change beside it fails it:
#    the rounded spellings judge the lines a change adds or rewrites, not
#    the files it touches. A moved file's
#    lines and a re-aligned line are not added. A spelling needs three
#    significant digits, an ungrouped one five digits, and must stand as a
#    whole number. Only path and line leave the script.
if [ -e "$state" ]; then
	mline=$(printf '%s\n' "$rows" | grep '^money|' | sed -n 1p || true)
	mout=$(printf '%s\n' "$rows" | grep -E '^(nlv|cash)[|]' || true)
	if [ -z "$reached" ]; then
		echo "check-no-account-data: money check SKIPPED — $why" >&2
	elif [ "$mline" = "money|paper|" ]; then
		echo "check-no-account-data: money check SKIPPED — the connected account is not the live book" >&2
	elif [ "${mline#money|unavailable|}" != "$mline" ]; then
		echo "check-no-account-data: money check SKIPPED — the daemon has no live account data (${mline#money|unavailable|})" >&2
	elif [ "$mline" != "money|available" ]; then
		echo "check-no-account-data: cannot read money figures from the daemon; the money check did not run" >&2
		status=1
	elif ! printf '%s\n' "$mout" | grep -q '^nlv|'; then
		echo "check-no-account-data: money check SKIPPED — the running daemon reports no live net liquidation value" >&2
	elif printf '%s\n' "$mout" | grep -q '^nlv|missing|'; then
		echo "check-no-account-data: the live account has no net liquidation value; fix internal/cmd/account-data" >&2
		echo "                       rather than skip the check" >&2
		status=1
	else
		# Whole units of every figure first ("all": the whole index), then
		# the rounded spellings within 2% ("new": lines added since the
		# merge base with origin/main, or every line without one).
		spellings=$(printf '%s\n' "$mout" | awk -F'|' '
			function sig(s) { gsub(/[^0-9]/, "", s); sub(/^0+/, "", s); sub(/0+$/, "", s); return length(s) }
			function grp(n, sep,   s, o) {
				for (s = sprintf("%d", n); length(s) > 3; s = substr(s, 1, length(s) - 3)) o = sep substr(s, length(s) - 2) o
				return s o
			}
			function put(s) { if (sig(s) >= 3 && !(s in seen)) { seen[s]; print tier, s } }
			function units(n) { if (n >= 10000) put(sprintf("%d", n)); put(grp(n, ",")); put(grp(n, ".")); put(grp(n, "_")) }
			$2 ~ /^-?[0-9]+([.][0-9]+)?$/ { v = $2 < 0 ? -$2 : $2; if (sig(sprintf("%d", v + 0.5)) >= 4) F[++nf] = v }
			END {
				tier = "all"; for (i = 1; i <= nf; i++) { units(int(F[i])); units(int(F[i] + 0.5)) }
				tier = "new"
				for (i = 1; i <= nf; i++) for (m = int(F[i] * 0.98 / 100) * 100 + 100; m <= F[i] * 1.02; m += 100) {
					units(m); put(m % 1000 ? sprintf("%d.%dk", m / 1000, m % 1000 / 100) : sprintf("%dk", m / 1000))
				}
			}')
		# Added lines as path:line, read from the hunk headers; -M follows a
		# moved file and -b a re-aligned line. Prefixes and context are pinned
		# and the base is the remote-tracking ref by its full name, so neither
		# the reader's diff settings nor a branch called origin/main changes
		# what counts as added. A hunk must hold exactly the removed and then
		# the added lines its header counts, and nothing else: a diff shaped
		# any other way (context lines, from a setting nobody thought of)
		# fails the check instead of passing a line. Paths are spelled as git
		# grep spells them, quoted ones included.
		added="$work/added"
		: >"$added"
		all=1
		if base=$(git merge-base HEAD refs/remotes/origin/main 2>/dev/null); then
			if git diff --cached -M -l0 -b -U0 --inter-hunk-context=0 --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ "$base" -- >"$added.diff"; then
				all=0
				awk '
					/^\\/ { next }
					old > 0 { if (/^-/) old--; else bad = 1; next }
					new > 0 { if (/^\+/) new--; else bad = 1; next }
					/^[-+ ]/ && !/^(---|\+\+\+) / { bad = 1; next }
					/^\+\+\+ / {
						f = substr($0, 5); sub(/\t$/, "", f)
						if (f ~ /^"b\//) f = "\"" substr(f, 4); else sub(/^b\//, "", f)
						next
					}
					/^@@ / {
						split(substr($2, 2), o, ","); split(substr($3, 2), a, ",")
						d = a[2] == "" ? 1 : a[2] + 0
						for (i = 0; i < d; i++) print f ":" a[1] + i
						old = o[2] == "" ? 1 : o[2] + 0; new = d
					}
					END { if (bad || old > 0 || new > 0) exit 3 }' "$added.diff" >"$added" || {
					echo "check-no-account-data: the diff against origin/main is not made of added and removed lines only; the money check did not run" >&2
					status=1
				}
			else
				echo "check-no-account-data: git diff failed; the money check did not run" >&2
				status=1
			fi
		fi
		raw=
		if [ -n "$spellings" ]; then
			raw=$(printf '%s\n' "$spellings" | cut -d' ' -f2 |
				git grep --cached -I -n -i -F -f - -- . ':!scripts/check-no-account-data_test.sh') || [ $? -eq 1 ] || {
				echo "check-no-account-data: git grep failed; the money check did not run" >&2
				status=1
			}
		fi
		# Every outgoing message is unpublished, including rounded money
		# spellings. Feed it through the same matcher as the file records.
		if [ -n "$messages" ]; then
			raw=$(printf '%s\n%s\n' "$raw" "$messages")
		fi
		# A spelling counts only as a whole number: not the tail of a longer
		# one (an ungrouped spelling may follow a comma: CSV, JSON), a hex
		# colour or an identifier, nor the head of a longer one, though cents
		# may follow.
		# The spellings reach awk through a private file: an environment
		# variable or argument would show the figures to other processes.
		printf '%s\n' "$spellings" >"$work/spellings"
		hits=$(printf '%s\n' "$raw" | awk -v cut="${cut:-0}" -v acut="${archive_cut:-0}" -v all="$all" -v added="$added" -v spellings="$work/spellings" '
			function digit(c) { return c ~ /[0-9]/ }
			BEGIN {
				while ((getline x < spellings) > 0) if (x != "") { T[++n] = substr(x, 1, 3); P[n] = substr(x, 5) }
				while ((getline x < added) > 0) C[x]
			}
			{
				if (!(i = index($0, ":"))) next
				f = substr($0, 1, i - 1); r = substr($0, i + 1); i = index(r, ":")
				l = substr(r, 1, i - 1); t = tolower(substr(r, i + 1))
				if ((f == "CHANGELOG.md" && cut > 0 && l + 0 >= cut) || (f == "docs/reference/changelog-archive.md" && acut > 0 && l + 0 >= acut)) next
				for (k = 1; k <= n; k++) {
					if (T[k] == "new" && !all && !((f ":" l) in C) && f !~ /^commit [0-9a-f]+$/) continue
					p = P[k]; kf = p ~ /k$/; g = substr(p, length(p) - 3, 1); sep = !kf && g ~ /[.,_]/ ? g : ""
					for (o = 0; (j = index(substr(t, o + 1), p)) > 0; o += j) {
						s = o + j; e = s + length(p); a = substr(t, e, 1)
						b = s > 1 ? substr(t, s - 1, 1) : ""; bb = s > 2 ? substr(t, s - 2, 1) : ""
						if (digit(b) || b == "#" || (!kf && b ~ /[a-z_]/) || (digit(bb) && (b == "." || sep != "" && b ~ /[.,_]/))) continue
						if (digit(a) || a ~ (kf ? "[a-z]" : "[a-z_]") || (a == sep && digit(substr(t, e + 1, 1)))) continue
						L[f] = L[f] (L[f] == "" ? "" : ",") l
						next
					}
				}
			}
			END { for (f in L) print "check-no-account-data: " f " names a money figure of the live book on line(s) " L[f] }' | sort)
		if [ -n "$hits" ]; then
			printf '%s\n' "$hits" >&2
			echo "                       the live book's NLV and cash balances must never be committed; use figures far from them" >&2
			status=1
		fi
		echo "check-no-account-data: money figures checked against the running daemon, NLV as of $(printf '%s\n' "$mout" |
			awk -F'|' '$1 == "nlv" { print $3 }' | sort -r | sed -n 1p)"
		printf '%s\n' "$mout" | grep -qE '^cash\|-?[0-9]' ||
			echo "check-no-account-data: cash balances not checked: the live proposal snapshot reports none (sweep off or ledger unavailable)"
	fi
fi

# 7) No terms of the owner's private projects. Canary describes each
#    mechanism in product terms; the private project that decided it, its
#    documents, requirement IDs and decision labels never enter the tree,
#    the changelog or an outgoing commit message. The term list is one POSIX
#    extended regular expression per line, matched without regard to case,
#    with # comments and blank lines ignored, and lives outside the
#    repository so that the terms themselves stay unpublished. Without a
#    daemon store (CI, contributor machines) a missing list skips with a
#    notice; a machine with a store never skips: the owner's machine is
#    where the terms are written. Only path and line leave the script.
terms_file=${XDG_CONFIG_HOME:-$home/.config}/ibkr/private-terms
terms=
[ ! -f "$terms_file" ] || terms=$(grep -v -E '^[[:space:]]*(#|$)' "$terms_file" || true)
if [ -n "$terms" ]; then
	patterns="$work/patterns"
	printf '%s\n' "$terms" >"$patterns"
	raw=$(git grep --cached -I -n -i -E -f "$patterns" -- .) || [ $? -eq 1 ] || {
		echo "check-no-account-data: git grep failed; the private terms check did not run" >&2
		status=1
	}
	if [ -n "$messages" ]; then
		message_hits=$(printf '%s\n' "$messages" | grep -i -E -f "$patterns") || [ $? -eq 1 ] || {
			echo "check-no-account-data: message grep failed; the private terms check did not run" >&2
			status=1
		}
		raw=$(printf '%s\n%s\n' "$raw" "$message_hits")
	fi
	hits=$(printf '%s\n' "$raw" | awk -F: \
		'NF > 2 { l[$1] = l[$1] (l[$1] == "" ? "" : ",") $2 }
		END { for (f in l) print "check-no-account-data: " f " names a private term on line(s) " l[f] }' | sort)
	if [ -n "$hits" ]; then
		printf '%s\n' "$hits" >&2
		echo "                       private projects, their documents, requirement IDs and decision labels stay out of Canary;" >&2
		echo "                       describe the mechanism in product terms and keep the provenance in the private project" >&2
		status=1
	fi
	echo "check-no-account-data: private terms checked against $(tilde "$terms_file")"
elif [ -e "$state" ]; then
	echo "check-no-account-data: no private term list at $(tilde "$terms_file");" >&2
	echo "                       a machine with a daemon store never skips the private terms check" >&2
	status=1
else
	echo "check-no-account-data: private terms check SKIPPED — no term list at $(tilde "$terms_file");" >&2
	echo "                       expected on CI and contributor machines" >&2
fi

[ "$status" -eq 0 ] && echo "check-no-account-data: OK"
exit "$status"
