// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentguard

import (
	"strings"
	"testing"
)

// The verdict for every way a shell line can reach the CLI: quoting,
// expansion, here documents, wrappers, aliases, nested shells and text handed
// to another program. The trading route is ready, so a refusal here comes
// from the shape of the line alone.
func TestShellFormVerdicts(t *testing.T) {
	ready := func() ([]byte, error) {
		return []byte(`{"mode":"live","live_override":"ready","can_write":true,"account":"U1234567","gateway_port":7496}`), nil
	}
	const (
		allow    = ""
		composed = "without shell composition"
		text     = "another program or a shell may run"
		retired  = "retired ibkr executable"
		settings = "Runtime settings are the owner's"
		daemon   = "Daemon destructive maintenance"
		tooDeep  = "too deeply"
		heredoc  = "A here document spells"
	)
	const write = "canary order cancel 42"
	for _, tc := range []struct{ name, line, want string }{
		{"plain write", write, allow},
		{"path to the binary", "./bin/" + write, allow},
		{"leading equals", "=" + write, allow},
		{"keyword before the write", "if " + write, allow},
		{"assignment before the write", "A=1 " + write, composed},
		{"comment after the write", write + " # done", allow},
		{"comment naming a write", "ls # " + write, composed},
		{"line continuation", "canary order \\\n cancel 42", allow},
		{"quoted name", `"canary" order cancel 42`, allow},
		{"split quotes", `c'a'nary order cancel 42`, allow},
		{"escaped letter", `can\ary order cancel 42`, allow},
		{"double quoted escape", `"can\ary" order cancel 42`, allow},
		{"ansi quoted name", `$'canary' order cancel 42`, composed},
		{"ansi hex name", `$'\x63anary' order cancel 42`, composed},
		{"brace expansion", "{canary,true} order cancel 42", composed},
		{"glob name", "/usr/bin/can?ry order cancel 42", composed},
		{"bracket name", "can[a]ry order cancel 42", composed},
		{"unknown argument", "canary order $VERB 42", composed},
		{"unknown quoted argument", `canary "$VERB" 42`, composed},
		{"list argument", `canary "$@"`, composed},
		{"substituted argument", "canary order $(echo cancel) 42", composed},
		{"backtick argument", "canary order `echo cancel` 42", composed},
		{"backtick in quotes", "canary order \"`echo cancel`\" 42", composed},
		{"braced argument", "canary order ${V} 42", composed},
		{"variable command", "C=canary\n$C order cancel 42", composed},
		{"variable command, quoted", "C=canary\n\"$C\" order cancel 42", composed},
		{"variable holding a write", "C='" + write + "'\n$C", text},
		{"substituted command", "$(which canary) order cancel 42", composed},
		{"process substitution", "cat <(" + write + ")", composed},
		{"redirected", write + " > out.txt", composed},
		{"redirected both", write + " &> out.txt", composed},
		{"stderr joined", write + " 2>&1", composed},
		{"piped", "yes | " + write, composed},
		{"background", write + " &", composed},
		{"second line", "ls\n" + write, composed},
		{"subshell", "(" + write + ")", composed},
		{"group", "{ " + write + "; }", composed},
		{"arithmetic then write", "echo $((1+2)); " + write, composed},
		{"sudo", "sudo -n " + write, text},
		{"nested wrappers", "env A=1 nohup " + write, text},
		{"wrapper around a shell", "timeout 5 bash -c '" + write + "'", text},
		{"wrapper around a reader", "env cat canary order cancel", text},
		{"shell string", `bash -c "` + write + `"`, text},
		{"eval", "eval " + write, text},
		{"xargs", "echo 42 | xargs canary order cancel", text},
		{"xargs with options", "echo 42 | xargs -n 1 -P 2 canary order cancel", text},
		{"xargs names a read", "echo 42 | xargs canary status", allow},
		{"xargs replace", "echo order | xargs -I{} canary {} cancel 42", text},
		{"parallel", "parallel canary ::: 'order cancel 42'", text},
		{"alias", "alias c='canary order'\nc cancel 42", composed},
		{"alias of a read", "alias c='canary status'\nc", allow},
		{"find exec", `find . -exec canary order cancel {} \;`, text},
		{"python string", `python3 -c 'os.system("` + write + `")'`, text},
		{"node argv", `node -e 'spawn("canary", ["order", "cancel", "42"])'`, text},
		{"write text in a reader", `grep "` + write + `" notes.txt`, composed},
		{"write text in a commit message", `git commit -m "explain ` + write + `"`, composed},
		{"here document to a shell", "bash <<'EOF'\n" + write + "\nEOF", text},
		{"here document to a reader", "cat <<'EOF' > notes.txt\nabout " + write + "\nEOF", composed},
		{"here document with tabs", "cat <<-EOF\n\tcanary status\n\tEOF\n" + write, composed},
		{"here document with substitution", "cat <<EOF\n$(" + write + ")\nEOF", composed},
		{"here document spelling the name", "cat <<'EOF' | bash\ncan\\ary status\nEOF", heredoc},
		{"here document continued line", "bash <<EOF\ncanary order \\\ncancel 42\nEOF", text},
		{"here document to a program", "python3 - <<'EOF'\nrun('" + write + "')\nEOF", text},
		{"here string to a shell", "bash <<< '" + write + "'", text},
		{"here string to a reader", "cat <<< 'canary status'", allow},
		{"retired name", "sudo ibkr status", retired},
		{"retired name in a shell", "bash -c 'ibkr status'", retired},
		{"retired name with a glob", "ib?r status", composed},
		{"owner setting", "canary settings set trading.freeze=false", settings},
		{"daemon wipe", "canary daemon wipe", daemon},
		{"daemon wipe through a shell", "sh -c 'canary daemon wipe'", text},
		{"too deep", strings.Repeat("$(", 12) + write + strings.Repeat(")", 12), tooDeep},
		{"help", "canary order cancel --help", allow},
		{"piped read", "canary status --json | jq .", allow},
		{"read in a loop", "for s in A B; do canary technical $s; done", allow},
		{"path that names the tool", "ls ~/dev/canary && git -C ~/dev/canary status", allow},
		{"build", "go build -o bin/canary ./cmd/canary", allow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := InspectCommand(tc.line, ready)
			if got.Allow != (tc.want == allow) || !strings.Contains(got.Reason, tc.want) {
				t.Errorf("%q\nallow=%v reason=%q, want %q", tc.line, got.Allow, got.Reason, tc.want)
			}
		})
	}
}
