#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/ibkr-account-data-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

# Private holdings and money data come only from the synthetic fixtures
# below, never from this machine's daemon store or cache.
export XDG_STATE_HOME="$test_root/state" XDG_CACHE_HOME="$test_root/cache" XDG_CONFIG_HOME="$test_root/config"
out="$test_root/out"
gate() { (cd "$repo" && ./scripts/check-no-account-data.sh) >"$out" 2>&1; }
fail() {
	echo "check-no-account-data test: $*" >&2
	sed 's/^/  | /' "$out" >&2
	exit 1
}
expect() { grep -Fq -- "$1" "$out" || fail "output lacks: $1"; }
withheld() { ! grep -qw -- "$1" "$out" || fail "failure output disclosed $1"; }
stage() {
	printf '%s\n' "$2" >"$repo/$1"
	git -C "$repo" add "$1"
}

repo="$test_root/repo"
mkdir -p "$repo/scripts"
cp "$repo_root/scripts/check-no-account-data.sh" "$repo/scripts/"
git init --quiet "$repo"
git -C "$repo" config user.name "Account Data Test"
git -C "$repo" config user.email "account-data-test@example.invalid"
printf '%s\n' 'safe fixture DU1234567' > "$repo/fixture.txt"
git -C "$repo" add .
gate || fail "safe fixture was rejected"

probe_lower="du987""6543"
printf '%s\n' "$probe_lower" > "$repo/fixture.txt"
git -C "$repo" add fixture.txt
if output="$(cd "$repo" && ./scripts/check-no-account-data.sh 2>&1)"; then
	echo "check-no-account-data test: lowercase non-placeholder ID was accepted" >&2
	exit 1
fi
if printf '%s\n' "$output" | grep -Fqi "$probe_lower"; then
	echo "check-no-account-data test: failure output disclosed the matched ID" >&2
	exit 1
fi

probe_upper="$(printf '%s' "$probe_lower" | tr '[:lower:]' '[:upper:]')"
printf 'fixture\000%s\000data\n' "$probe_upper" > "$repo/fixture.bin"
git -C "$repo" add fixture.bin
stage fixture.txt 'safe fixture DU1234567'
! gate || fail "binary non-placeholder ID was accepted"
expect "fixture.bin contains 1 non-placeholder IBKR account ID occurrence(s)"
withheld "$probe_upper"
git -C "$repo" rm --quiet --cached fixture.bin

# A file is checked whatever its name: spaces and quotes hide nothing.
mkdir -p "$repo/notes dir"
printf 'see %s here\n' "$probe_upper" >"$repo/notes dir/it's a \"note\".txt"
git -C "$repo" add "notes dir"
! gate || fail "a non-placeholder ID in a file with spaces in its name was accepted"
expect "notes dir/it's a \"note\".txt contains 1 non-placeholder IBKR account ID occurrence(s)"
withheld "$probe_upper"
git -C "$repo" rm --quiet -r --cached "notes dir"
rm -rf "$repo/notes dir"

# A tracked executable over the 64 KiB size gate fails.
{ printf '\317\372\355\376'; head -c 70000 /dev/zero; } >"$repo/tool"
git -C "$repo" add tool
! gate || fail "a tracked Mach-O executable was accepted"
expect "compiled executable(s) tracked"
git -C "$repo" rm --quiet --cached tool

# Holdings. No store and no cache is a contributor machine: skip, loudly;
# the money check skips silently.
gate || fail "tree without private holdings data was rejected"
expect "holdings check SKIPPED"
! grep -q money "$out" || fail "the money check spoke without private data"
expect "private terms check SKIPPED"

# Private terms come from a list outside the repository: one expression per
# line, comments and blank lines ignored, matched without regard to case.
# Only path and line leave the script.
terms_file="$XDG_CONFIG_HOME/ibkr/private-terms"
mkdir -p "${terms_file%/*}"
printf '%s\n' '# synthetic private terms' '' 'zq-private-[0-9]+' 'zq[- ]quartz' > "$terms_file"
stage fixture.txt 'safe fixture DU1234567; quartz, zq-private and zq-public-7 pass'
gate || fail "text near a private term was flagged"
expect "private terms checked against"
stage fixture.txt 'safe fixture DU1234567
the Zq-Quartz note
and ZQ-PRIVATE-42'
! gate || fail "private terms in a staged file were accepted"
expect "fixture.txt names a private term on line(s) 2,3"
withheld Zq-Quartz
withheld ZQ-PRIVATE-42
stage fixture.txt 'safe fixture DU1234567'

# A synthetic denylist injected through the private cache. Matching is
# whole-token and case-sensitive; a single letter and Canary's own market
# instruments are counted, not checked.
mkdir -p "$XDG_CACHE_HOME/ibkr"
printf '%s\n' '# as of 2026-01-02' ZQXW QZ Q SPY > "$XDG_CACHE_HOME/ibkr/holdings-denylist"
stage fixture.txt 'zqxw ZQXWV AZQXW ZQXW_2 qz QZX; Q and A; SPY puts'
gate || fail "a non-token, lowercase, single-letter or instrument use was flagged"
expect "holdings checked against the private cache (no daemon store at"
expect "2 held ticker(s) not checked"

stage a.go 'Symbol: "ZQXW"'
stage b.sh 'canary proposals reduce QZ --percent 25 --json'
! gate || fail "synthetic holdings in code were accepted"
expect "a.go names a current holding on line(s) 1"
expect "b.sh names a current holding on line(s) 1"
withheld ZQXW
withheld QZ
git -C "$repo" rm --quiet --cached a.go b.sh

# Public reference lists, binary blobs and released CHANGELOG sections are
# out of scope; the section being prepared above them is not.
mkdir -p "$repo/internal/breadth/spx"
stage internal/breadth/spx/members_data.go '{"ZQXW", "QZ"}'
printf 'blob\000ZQXW\000\n' > "$repo/holding.bin"
git -C "$repo" add holding.bin
stage CHANGELOG.md '# Changelog

## v1.0.0 — 2026-01-01 00:00 CET
- Held ZQXW.'
git -C "$repo" commit --quiet -m base
git -C "$repo" tag v1.0.0
gate || fail "a public list, binary blob or released changelog section was flagged"
stage CHANGELOG.md '# Changelog

## v1.1.0 — 2026-02-01 00:00 CET
- Sold QZ.

## v1.0.0 — 2026-01-01 00:00 CET
- Held ZQXW.'
! gate || fail "an unreleased changelog section naming a holding was accepted"
expect "CHANGELOG.md names a current holding on line(s) 4"
git -C "$repo" checkout --quiet HEAD -- CHANGELOG.md

# The pre-commit hook runs the gate on exactly what is committed.
cp "$repo_root/scripts/pre-commit" "$repo/scripts/"
git -C "$repo" config core.hooksPath .git/hooks
mkdir -p "$repo/.git/hooks"
ln -s ../../scripts/pre-commit "$repo/.git/hooks/pre-commit"
stage fixture.txt "commit $probe_upper"
! git -C "$repo" commit --quiet -m leak >"$out" 2>&1 || fail "the pre-commit hook let a non-placeholder ID through"
expect "the account-data gate blocked this commit"
withheld "$probe_upper"
stage fixture.txt 'safe fixture DU1234567'
git -C "$repo" commit --quiet -m clean >"$out" 2>&1 || fail "the pre-commit hook blocked a clean commit"
rm "$repo/.git/hooks/pre-commit"

# Commit messages are publication content too. Use a separate synthetic
# repository so published-message controls cannot affect the file fixtures.
index_repo="$repo"
message_repo="$test_root/messages"
mkdir -p "$message_repo/scripts"
cp "$repo_root/scripts/check-no-account-data.sh" "$message_repo/scripts/"
git init --quiet "$message_repo"
git -C "$message_repo" config user.name "Account Data Test"
git -C "$message_repo" config user.email "account-data-test@example.invalid"
git -C "$message_repo" config core.hooksPath .git/hooks
printf 'safe fixture\n' > "$message_repo/fixture.txt"
git -C "$message_repo" add .
git -C "$message_repo" commit --quiet -m 'Synthetic published base'
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
repo="$message_repo"
message_commit() {
	git -C "$message_repo" commit --quiet --allow-empty -m "$1"
	message_sha=$(git -C "$message_repo" rev-parse HEAD)
}
message_commit 'Synthetic subject

The current holding is ZQXW.'
holding_sha="$message_sha"
message_commit 'Later safe subject'
! gate || fail "an older unpublished commit body naming a holding was accepted"
expect "commit $holding_sha names a current holding on line(s) 3"
withheld ZQXW
# Already published commits are not newly disclosed by this push.
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
gate || fail "a published commit message was rescanned as outgoing"
message_commit "Synthetic subject

Account $probe_lower"
! gate || fail "an unpublished commit body containing an account ID was accepted"
expect "commit $message_sha contains a non-placeholder IBKR account ID on line 3"
withheld "$probe_lower"
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
message_commit 'Synthetic subject

On the zq quartz note.'
! gate || fail "an unpublished commit body naming a private term was accepted"
expect "commit $message_sha names a private term on line(s) 3"
withheld "zq quartz"
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
message_commit 'SPY, DU1234567, zqxw and ZQXWV are allowed examples'
gate || fail "commit messages did not preserve the existing ID and holdings allowlists"
# Enumeration or message reads failing cannot silently drop this scope.
mkdir -p "$test_root/message-bin"
for failed_command in rev-list show; do
	printf '#!/bin/sh\ncase "$1" in %s) exit 128 ;; esac\nexec "%s" "$@"\n' "$failed_command" "$(command -v git)" > "$test_root/message-bin/git"
	chmod +x "$test_root/message-bin/git"
	! (cd "$repo" && PATH="$test_root/message-bin:$PATH" ./scripts/check-no-account-data.sh) > "$out" 2>&1 ||
		fail "failed outgoing $failed_command read passed the gate"
	expect "the message check did not run"
	withheld ZQXW
	withheld "$probe_lower"
done
repo="$index_repo"

# The gate never opens daemon.db: only the daemon may, because an outside
# SQLite opener resets a live daemon's shared memory if the daemon's lock on
# it is lost. It asks the running daemon through `go run
# ./internal/cmd/account-data`, which never starts one. A go first on PATH stands
# in for that reader: it prints $reader_rows and exits $reader_code. A
# sqlite3 beside it records any call.
db="$XDG_STATE_HOME/ibkr/daemon.db"
cache="$XDG_CACHE_HOME/ibkr/holdings-denylist"
mkdir -p "${db%/*}" "$test_root/fake-bin"
printf 'not a database\n' >"$db"
printf '#!/bin/sh\necho "$*" >>"%s"\nexit 1\n' "$test_root/sqlite-calls" >"$test_root/fake-bin/sqlite3"
printf '#!/bin/sh\n[ "$*" = "run ./internal/cmd/account-data" ] || exit 99\ncat "%s"\nexit "$(cat "%s")"\n' \
	"$test_root/reader-rows" "$test_root/reader-code" >"$test_root/fake-bin/go"
chmod +x "$test_root/fake-bin/sqlite3" "$test_root/fake-bin/go"
export PATH="$test_root/fake-bin:$PATH"
reader() { printf '%s\n' "$2" >"$test_root/reader-rows"; echo "$1" >"$test_root/reader-code"; }
held_rows='holdings|available|2026-02-02
held|ZQXNEW
held|ZQXOPT
held|ZQXOPT1
held|ZQXB
held|ZQXB'
book='money|available
nlv|618034.27|2026-02-02'
cash='cash|314159.26|
cash|298765.43|
cash|-271828.18|
cash|7153.86|
cash|950.25|
cash|40000|'

# No daemon and no cache on a machine with a daemon store: the holdings
# check fails, the money check skips loudly.
rm -f "$cache"
reader 2 ''
stage fixture.txt 'safe fixture DU1234567'
! gate || fail "a daemon store without a reachable daemon or cache skipped the holdings check"
expect "no daemon reachable"
expect "never skips the holdings check"
expect "money check SKIPPED — no daemon reachable"

# A machine with a daemon store never skips the private terms check either.
mv "$terms_file" "$terms_file.away"
! gate || fail "a daemon store without a private term list skipped the private terms check"
expect "never skips the private terms check"
mv "$terms_file.away" "$terms_file"

# The running daemon's positions are the denylist, option roots and
# underlyings included; the gate keeps a private copy for when the daemon
# is down.
reader 0 "$held_rows
$book
$cash"
stage fixture.txt 'closed ZQXOLD, traded ZQXTRD'
gate || fail "a ticker the daemon does not hold was flagged"
expect "holdings checked against the running daemon, positions as of 2026-02-02"
[ "$(grep -v '^#' "$cache" | tr '\n' ' ')" = "ZQXB ZQXNEW ZQXOPT ZQXOPT1 " ] || fail "cache does not hold the daemon's positions"
[ -n "$(find "$cache" -perm 600)" ] || fail "cache is not private (0600)"
stage fixture.txt 'close the ZQXOPT calls'
! gate || fail "an option underlying the daemon holds was accepted"
withheld ZQXOPT

# A daemon that is down or cannot reach the broker leaves the private copy
# in force; an empty answer from a disconnected broker proves nothing.
reader 2 ''
! gate || fail "the private copy was not used without a daemon"
expect "holdings checked against the private cache (no daemon reachable)"
reader 0 'holdings|unavailable|not_connected
money|unavailable|not_connected'
! gate || fail "the private copy was not used without broker data"
expect "holdings checked against the private cache (the daemon has no broker data: not_connected)"
expect "money check SKIPPED — the daemon has no live account data (not_connected)"

# A paper or unidentified book cannot replace the saved live symbols, even
# when its own holdings are empty. The reader emits unavailable for both.
saved_holdings=$(cat "$cache")
reader 0 'holdings|unavailable|the selected account is not live
money|paper|'
! gate || fail "a paper session bypassed the saved live holding"
expect "holdings checked against the private cache"
[ "$(cat "$cache")" = "$saved_holdings" ] || fail "paper scope replaced the live denylist"
withheld ZQXOPT

# A failed holdings grep fails the check rather than passing it.
reader 0 "$held_rows
$book
$cash"
mkdir -p "$test_root/bin"
printf '#!/bin/sh\ncase " $* " in *" grep --cached -I "*) exit 128 ;; esac\nexec %s "$@"\n' "$(command -v git)" >"$test_root/bin/git"
chmod +x "$test_root/bin/git"
stage fixture.txt 'safe fixture DU1234567'
! (cd "$repo" && PATH="$test_root/bin:$PATH" ./scripts/check-no-account-data.sh) >"$out" 2>&1 || fail "a failed holdings grep passed"
expect "git grep failed"

# A flat live book has nothing to check and says so.
reader 0 "holdings|available|2026-02-02
$book"
gate || fail "a flat live book was rejected"
expect "the running daemon reports no current holdings"
reader 0 "$held_rows
$book
$cash"
gate || fail "the live book was rejected on a clean tree"
expect "money figures checked against the running daemon, NLV as of 2026-02-02"

# Each row is staged alone; a flagged row fails without echoing a figure.
# Without origin/main every file is unpublished, so rounded spellings
# within 2% apply (605,700 to 630,300 for the NLV). Round numbers, a figure
# inside a longer number, colours and hashes pass.
while IFS= read -r row; do
	want=${row%%: *} text=${row#*: }
	stage money.md "$text"
	if gate </dev/null; then got=pass; else got=flag; fi
	[ "$got" = "$want" ] || fail "money row wanted $want, got $got: $text"
	[ "$want" = flag ] || continue
	expect "money.md names a money figure of the live book on line(s) 1"
	for digits in $(printf '%s\n' "$text" | grep -oE '[0-9]{3,}'); do withheld "$digits"; done
done <<'EOF'
flag: NLV 618,034.27 EUR
flag: 618,034.27 EUR is the book
flag: 618k book
flag: NLV 618.034,27 EUR
flag: "net_liquidation": 618034.27,
flag: {"equity":[0,618034.27]}
flag: 2025-12-31,618034.27,EUR
flag: nlv := 618_034.27
flag: NetLiquidation: 618_000,
flag: a book of €618,034
flag: NLV 618034 EUR
flag: about 618,000 EUR
flag: about 618.000 EUR
flag: roughly 618K
flag: func TestSweepBookOf618k(t *testing.T) {
flag: after a 2% fall, 605,700
flag: after a 2% rise, 630,300
flag: a 629.8k book
flag: EUR cash 314,159.26
flag: | EUR | 314.159,26 |
flag: Cash: new(314159.3),
flag: EUR cash of about 314,200
flag: EUR 314.2k
flag: settled EUR 298,765.43
flag: USD is borrowed: −271,828.18 USD
flag: "USD": -271800,
flag: about 272k USD
flag: GBP 7,153.86
flag: GBP 7.154
pass: an older 123,987 and a paper 864,197 are not the live book
pass: 1,618,034 is another number
pass: a ratio of 0.618034
pass: 618,034,270 shares
pass: colour #618034
pass: digest a618034f
pass: 618km away
pass: after a 2% fall, 605,600
pass: after a 2% rise, 630,400
pass: about 620,000 or 630k
pass: build 7153 passed
pass: a constant of 7.1534
pass: CHF 950.25 and HKD 40,000
EOF

# Published lines are judged on whole units only: a rounded figure already
# on origin/main passes while its line stands, whatever else its file
# gains, however the line is re-aligned and wherever the file moves. A line
# a change adds or rewrites is judged in full, and a whole figure never
# passes.
sized='# Sizing

The first paragraph of a note.
x := 1 // sized for 630,300
The last paragraph of a note.'
stage sized.md "$sized"
stage aaa.md "$sized"
git -C "$repo" commit --quiet -m sized
git -C "$repo" update-ref refs/remotes/origin/main HEAD
gate || fail "a published rounded figure in an unchanged file was flagged"
stage sized.md "$sized
A sentence added below."
gate || fail "a published rounded figure was flagged for a line added beside it"
stage sized.md "$(printf '%s\n' "$sized" | sed 's|x := 1 //|x    := 1   //|')"
gate || fail "a published rounded figure was flagged for its re-aligned line"
stage sized.md "$sized
and 605,700 below"
! gate || fail "a rounded figure on an added line was accepted"
expect "sized.md names a money figure of the live book on line(s) 6"
# The reader's own diff settings change nothing about which lines are added:
# not a prefix, not context that fuses two hunks of an earlier file, not a
# branch that borrows the remote's name.
stage aaa.md "$(printf '%s\n' "$sized" | sed 's|^The first|An inserted line.\nThe first|; s|^The last|Another inserted line.\nThe last|')"
for setting in diff.mnemonicPrefix=true diff.noprefix=true diff.interHunkContext=3; do
	git -C "$repo" config "${setting%%=*}" "${setting#*=}"
	! gate || fail "a rounded figure on an added line was accepted under $setting"
	expect "sized.md names a money figure of the live book on line(s) 6"
	git -C "$repo" config --unset "${setting%%=*}"
done
! (cd "$repo" && GIT_DIFF_OPTS=--unified=3 ./scripts/check-no-account-data.sh) >"$out" 2>&1 || fail "a rounded figure on an added line was accepted under GIT_DIFF_OPTS"
expect "sized.md names a money figure of the live book on line(s) 6"
git -C "$repo" branch origin/main HEAD
git -C "$repo" commit --quiet -m "local work on a branch that is not the remote's"
! gate || fail "a rounded figure on an added line was accepted beside a local branch named origin/main"
expect "sized.md names a money figure of the live book on line(s) 6"
git -C "$repo" reset --quiet --soft HEAD^
git -C "$repo" branch --quiet -D origin/main
# A diff that arrives with context lines after all (here a git that turns
# -U0 into -U3) is not read as if it were the expected shape: the check
# fails and says so.
mkdir -p "$test_root/gitbin"
real_git=$(command -v git)
cat >"$test_root/gitbin/git" <<EOF
#!/bin/sh
for a do shift; [ "\$a" != -U0 ] || a=-U3; set -- "\$@" "\$a"; done
exec "$real_git" "\$@"
EOF
chmod +x "$test_root/gitbin/git"
! (cd "$repo" && PATH="$test_root/gitbin:$PATH" ./scripts/check-no-account-data.sh) >"$out" 2>&1 || fail "a diff with context lines was read as added lines"
expect "is not made of added and removed lines only"
# A path marked -diff is one the text checks cannot read: say so and fail.
printf '%s\n' 'sized.md -diff' >"$repo/.git/info/attributes"
! gate || fail "a path hidden from the text checks by -diff was accepted"
expect "sized.md is marked -diff"
rm "$repo/.git/info/attributes"
git -C "$repo" checkout --quiet HEAD -- aaa.md
stage sized.md "$(printf '%s\n' "$sized" | sed 's|630,300|630,300 again|')"
! gate || fail "a rounded figure on a rewritten line was accepted"
expect "sized.md names a money figure of the live book on line(s) 4"
stage sized.md "$sized"
git -C "$repo" mv sized.md moved.md
stage moved.md "$sized
A sentence added after the move."
gate || fail "a published rounded figure was flagged because its file moved"
stage moved.md "$sized
and 605,700 after the move"
! gate || fail "a rounded figure added to a moved file was accepted"
expect "moved.md names a money figure of the live book on line(s) 6"
git -C "$repo" reset --quiet HEAD -- sized.md moved.md
rm "$repo/moved.md"
git -C "$repo" checkout --quiet HEAD -- sized.md
git -C "$repo" rm --quiet aaa.md
stage whole.md 'NLV 618,034'
git -C "$repo" commit --quiet -m whole
git -C "$repo" update-ref refs/remotes/origin/main HEAD
! gate || fail "a published whole figure was accepted"
expect "whole.md names a money figure of the live book on line(s) 1"
git -C "$repo" rm --quiet sized.md whole.md
git -C "$repo" commit --quiet -m unpublish
git -C "$repo" update-ref -d refs/remotes/origin/main

# Released CHANGELOG sections are out of scope here too.
stage CHANGELOG.md '# Changelog

## v1.1.0 — 2026-02-01 00:00 CET
- Sized against a 618k book.

## v1.0.0 — 2026-01-01 00:00 CET
- Held ZQXW at NLV 618,034.'
! gate || fail "an unreleased changelog section naming a money figure was accepted"
grep -qx 'check-no-account-data: CHANGELOG.md names a money figure of the live book on line(s) 4' "$out" ||
	fail "only the unreleased changelog line should be named"
git -C "$repo" checkout --quiet HEAD -- CHANGELOG.md

# A failed money grep fails the check; a live account whose NLV the broker
# did not send means the read changed shape: fail rather than skip. A book
# without observed cash leaves cash unchecked and says so.
! (cd "$repo" && PATH="$test_root/bin:$PATH" ./scripts/check-no-account-data.sh) >"$out" 2>&1 || fail "a failed money grep passed"
expect "git grep failed; the money check did not run"
reader 0 "$held_rows
money|available
nlv|missing|2026-02-02"
! gate || fail "a live book without a readable NLV was accepted"
expect "has no net liquidation value"
reader 0 "$held_rows
$book"
gate || fail "a cash ledger gap failed the gate"
expect "cash balances not checked"

# Outgoing messages use the same live-money spellings and boundary rules
# as unpublished files, including rounded figures. Only SHA and line escape.
reader 0 "$held_rows
$book
$cash"
repo="$message_repo"
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
message_commit 'Synthetic subject

A 618k book and cash of 314,159.26.'
! gate || fail "unpublished commit-body money figures were accepted"
expect "commit $message_sha names a money figure of the live book on line(s) 3"
withheld 618k
withheld 314
git -C "$message_repo" update-ref refs/remotes/origin/main HEAD
message_commit 'An older 123,987, a paper 864,197 and digest a618034f are not live figures'
gate || fail "message money matching diverged from the file boundary rules"
repo="$index_repo"

# The gate judges what is staged: a staged file whose working-tree copy
# differs or is gone, and a staged .gitattributes, are judged as staged.
{ printf '\317\372\355\376'; head -c 70000 /dev/zero; } >"$repo/tool"
git -C "$repo" add tool
printf 'notes\n' >"$repo/tool"
! gate || fail "a staged executable with a harmless working-tree copy was accepted"
expect "compiled executable(s) tracked"
rm "$repo/tool"
! gate || fail "a staged executable missing from the working tree was accepted"
expect "compiled executable(s) tracked"
git -C "$repo" rm --quiet --cached tool
stage page.html '<p>notes</p>'
rm "$repo/page.html"
! gate || fail "a staged root HTML page missing from the working tree was accepted"
expect "HTML file(s) at repo root"
git -C "$repo" rm --quiet --cached page.html
stage .gitattributes 'fixture.txt -diff'
printf '\n' >"$repo/.gitattributes"
! gate || fail "a staged -diff attribute was accepted"
expect "fixture.txt is marked -diff"
git -C "$repo" reset --quiet -- .gitattributes
printf '%s\n' 'fixture.txt -diff' >"$repo/.gitattributes"
gate || fail "an unstaged -diff attribute failed the gate"
rm "$repo/.gitattributes"

# Live figures and holdings reach the matchers through private files, never
# through the environment or an argument list another process can read.
# Temporary files are private and gone when the gate ends, however it ends.
tmp="$test_root/tmp" spy_log="$test_root/spy-log" perm_log="$test_root/perm-log"
mkdir -p "$tmp" "$test_root/spy-bin"
for tool in awk grep git; do
	printf '#!/bin/sh\n{ env; printf "%%s\\n" "$@"; } >>"%s"\n' "$spy_log" >"$test_root/spy-bin/$tool"
	[ "$tool" != git ] || printf 'ls -lA "$TMPDIR" "$TMPDIR"/* >>"%s" 2>/dev/null\n' "$perm_log" >>"$test_root/spy-bin/$tool"
	printf 'exec "%s" "$@"\n' "$(command -v "$tool")" >>"$test_root/spy-bin/$tool"
	chmod +x "$test_root/spy-bin/$tool"
done
spied() { (cd "$repo" && TMPDIR="$tmp" PATH="$test_root/spy-bin:$PATH" ./scripts/check-no-account-data.sh) >"$out" 2>&1; }
stage money.md 'NLV 618,034.27 EUR and ZQXNEW'
! spied || fail "a staged figure and holding were accepted"
expect "money.md names a money figure of the live book on line(s) 1"
expect "money.md names a current holding on line(s) 1"
git -C "$repo" update-ref refs/remotes/origin/main HEAD
! spied || fail "a staged figure on an added line was accepted"
expect "money.md names a money figure of the live book on line(s) 1"
for secret in 618034 618,034 314159 ZQXNEW; do
	! grep -qF -- "$secret" "$spy_log" || { : >"$out"; fail "a live figure or holding reached a process environment or argument list"; }
done
! grep -E '^[-d]' "$perm_log" | grep -vE '^(-rw-------|drwx------)' >"$out" || fail "a temporary file is readable by others"
[ -z "$(ls -A "$tmp")" ] || { ls -A "$tmp" >"$out"; fail "temporary files were left behind"; }
printf '#!/bin/sh\n[ "$1" != diff ] || kill -TERM "$PPID"\nexec "%s" "$@"\n' "$(command -v git)" >"$test_root/spy-bin/git"
! spied || fail "an interrupted gate passed"
[ -z "$(ls -A "$tmp")" ] || { ls -A "$tmp" >"$out"; fail "temporary files were left behind by an interrupted gate"; }
git -C "$repo" update-ref -d refs/remotes/origin/main
git -C "$repo" checkout --quiet HEAD -- money.md

[ ! -e "$test_root/sqlite-calls" ] || { cat "$test_root/sqlite-calls" >"$out"; fail "the gate ran sqlite3 against the daemon store"; }

# The release front doors push nothing; their internal bodies must run the
# privacy gate before their first push. Later CI is already past disclosure.
python3 - "$repo_root/Makefile" <<'PY_RELEASE_ORDER'
from pathlib import Path
import sys
text = Path(sys.argv[1]).read_text().splitlines()
for target in ("release:", "release-candidate:", "_release-candidate-run:", "_release-run:"):
    start = next(i for i, line in enumerate(text) if line.startswith(target))
    gated = False
    found_push = False
    for line in text[start + 1:]:
        if line and not line.startswith(("\t", "#", " ")):
            break
        if line.startswith("\t") and "$(MAKE) account-data-check" in line:
            gated = True
        if line.startswith("\t") and "git push " in line:
            found_push = True
            if not gated:
                raise SystemExit(f"{target} first push precedes the account-data gate")
            break
    if not target.startswith("_") and found_push:
        raise SystemExit(f"{target} the front door may not push; its internal body does, after its checks")
    if target.startswith("_") and not found_push:
        raise SystemExit(f"{target} publication boundary missing")
PY_RELEASE_ORDER

echo "check-no-account-data test: OK"
