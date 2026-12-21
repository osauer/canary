// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentguard

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	opaqueMark = "\x01"
	splitMark  = "\x02"
	varMark    = "\x03"

	maxScanDepth = 8
	maxScanWork  = 6000
)

var (
	assignPrefixRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	codeHintRE     = regexp.MustCompile(`[ \t\n\r();&|` + "`$" + `]`)
	digitsOnlyRE   = regexp.MustCompile(`^[0-9]+$`)
)

type invocation struct {
	direct bool
	args   []string
}

type heredocSpec struct {
	delim  string
	quoted bool
	tabs   bool
	kind   string
}

type scanner struct {
	commandLine  string
	scanOps      bool
	scanCommands int
	retired      bool
	work         int
	invocations  []invocation
	bagTexts     []string
	varNames     []string
	varValues    []string
	aliasNames   []string
	aliasValues  []string
	blockErr     string
}

func newScanner(commandLine string) *scanner {
	return &scanner{commandLine: commandLine}
}

func (s *scanner) fail(msg string) {
	if s.blockErr == "" {
		s.blockErr = msg
	}
}

func isWrapper(name string) bool {
	switch name {
	case "command", "builtin", "exec", "env", "time", "nohup", "nice", "ionice",
		"stdbuf", "sudo", "doas", "su", "busybox", "xargs", "timeout", "gtimeout",
		"watch", "caffeinate", "setsid", "chronic", "unbuffer", "flock", "parallel",
		"script", "arch":
		return true
	}
	return false
}

func isShell(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "mksh", "fish", "eval", "source", ".":
		return true
	}
	return false
}

func isDataReader(name string) bool {
	switch name {
	case ":", "echo", "printf", "cat", "head", "tail", "less", "wc", "ls", "cd",
		"pwd", "grep", "egrep", "fgrep", "rg", "ag", "git", "gh", "jq", "sort",
		"uniq", "diff", "cmp", "tr", "cut", "mkdir", "touch", "rm", "cp", "mv",
		"ln", "stat", "basename", "dirname", "realpath", "readlink", "which",
		"type", "test", "[", "[[", "true", "false", "tee":
		return true
	}
	return false
}

func baseOf(word string) string {
	if len(word) > 256 {
		tail := word[len(word)-256:]
		if !strings.Contains(tail, "/") && strings.Contains(word, opaqueMark) {
			tail += opaqueMark
		}
		word = tail
	}
	if idx := strings.LastIndexByte(word, '/'); idx >= 0 {
		return word[idx+1:]
	}
	return word
}

func isWordPartByte(b byte) bool {
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '.', '_', '/', '=', ':', '@', '%', '~', '^', '-', '\x01', '\x02':
		return true
	}
	return false
}

func splitWordParts(w string) []string {
	var parts []string
	start := -1
	for i := range len(w) {
		if isWordPartByte(w[i]) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			parts = append(parts, w[start:i])
			start = -1
		}
	}
	if start >= 0 {
		parts = append(parts, w[start:])
	}
	return parts
}

func widenArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if strings.Contains(a, splitMark) {
			out = append(out, opaqueMark, opaqueMark, opaqueMark)
		} else {
			out = append(out, a)
		}
	}
	return out
}

func (s *scanner) recordInvocation(direct bool, args ...string) {
	cp := make([]string, len(args))
	copy(cp, args)
	s.invocations = append(s.invocations, invocation{direct: direct, args: cp})
}

func commandKind(words []string) string {
	for _, x := range words {
		switch x {
		case "if", "then", "else", "elif", "do", "while", "until", "!", "coproc":
			continue
		}
		if assignPrefixRE.MatchString(x) {
			continue
		}
		if cut, _, ok := strings.Cut(x, varMark); ok {
			x = cut
		}
		base := baseOf(strings.TrimPrefix(x, "="))
		if isShell(base) || isWrapper(base) || strings.Contains(base, opaqueMark) {
			return "code"
		}
		if !isDataReader(base) {
			return "other"
		}
		return "data"
	}
	return "data"
}

func (s *scanner) noteAssignment(w string, persist bool) {
	name, value, _ := strings.Cut(w, "=")
	if reachRE.MatchString(value) {
		s.bagTexts = append(s.bagTexts, value)
		if strings.ContainsAny(value, " \t\n\r") {
			parts := splitWordParts(value)
			for k, p := range parts {
				if p == "canary" || strings.HasSuffix(p, "/canary") {
					args := append([]string(nil), parts[k+1:]...)
					args = append(args, opaqueMark, opaqueMark, opaqueMark)
					s.recordInvocation(false, args...)
				}
			}
		}
	}
	if persist && !strings.HasSuffix(name, "+") {
		s.varNames = append(s.varNames, name)
		s.varValues = append(s.varValues, value)
	}
}

func (s *scanner) resolveVar(name string) string {
	re, err := regexp.Compile(fmt.Sprintf(`(^|[^A-Za-z0-9_${])%s[^A-Za-z0-9_](.*[^A-Za-z0-9_${])?%s([^A-Za-z0-9_]|$)`, regexp.QuoteMeta(name), regexp.QuoteMeta(name)))
	if err != nil || re.MatchString(s.commandLine) {
		return ""
	}
	val := ""
	for k, n := range s.varNames {
		if n == name {
			val = s.varValues[k]
		}
	}
	if strings.ContainsAny(val, opaqueMark+splitMark+" \t\n\r*?[") {
		return ""
	}
	return val
}

func (s *scanner) analyzeCommand(depth int, w []string) {
	if s.blockErr != "" {
		return
	}
	s.work++
	if depth > maxScanDepth || s.work > maxScanWork {
		s.fail("This command nests substitutions, shells or wrappers too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands.")
		return
	}
	n := len(w)
	i := 0
	for i < n {
		switch w[i] {
		case "if", "then", "else", "elif", "do", "while", "until", "!", "coproc":
			i++
			continue
		}
		break
	}
	prefixed := false
	for i < n && assignPrefixRE.MatchString(w[i]) {
		i++
		prefixed = true
	}
	persist := i >= n
	for k := range i {
		if assignPrefixRE.MatchString(w[k]) {
			s.noteAssignment(w[k], persist)
		}
	}
	if i >= n {
		return
	}

	first := strings.TrimPrefix(w[i], "=")
	varName := ""
	if before, after, ok := strings.Cut(first, varMark); ok {
		first = before
		varName = after
	}
	name := baseOf(first)
	lit := first
	before, after := "", ""
	maybeCanary := false
	if strings.Contains(first, opaqueMark) && len(first) <= 256 {
		lit = strings.ReplaceAll(first, opaqueMark, "")
		lit = strings.ReplaceAll(lit, splitMark, "")
		lit = strings.ReplaceAll(lit, "*", "")
		lit = strings.ReplaceAll(lit, "?", "")
		idxFirst := strings.Index(first, opaqueMark)
		idxLast := strings.LastIndex(first, opaqueMark)
		before = first[:idxFirst]
		after = strings.TrimPrefix(first[idxLast+len(opaqueMark):], splitMark)
	}
	for _, cand := range []string{name, baseOf(lit), baseOf(before), after} {
		if cand == "ibkr" {
			s.retired = true
		} else if cand == "canary" {
			maybeCanary = true
		}
	}

	if name == "alias" {
		for k := i + 1; k < n; k++ {
			if aName, aVal, ok := strings.Cut(w[k], "="); ok && reachRE.MatchString(aVal) {
				s.aliasNames = append(s.aliasNames, aName)
				s.aliasValues = append(s.aliasValues, aVal)
			}
		}
	}
	for k := range len(s.aliasNames) {
		if name == s.aliasNames[k] {
			expanded := append(splitWordParts(s.aliasValues[k]), w[i+1:]...)
			s.analyzeCommand(depth+1, expanded)
		}
	}

	data := isDataReader(name)
	if isWrapper(name) {
		cands := 0
		for k := i + 1; k < n; k++ {
			t := strings.TrimPrefix(w[k], "=")
			base := baseOf(t)
			if base == "ibkr" {
				s.retired = true
			}
			if strings.HasPrefix(t, "-") && !strings.Contains(t, opaqueMark) {
				continue
			}
			if isWrapper(base) || isShell(base) {
				s.analyzeCommand(depth+1, w[k:])
				break
			}
			if base == "canary" || strings.Contains(base, opaqueMark) {
				cands++
				if cands > 8 {
					s.recordInvocation(false, opaqueMark)
					break
				}
				s.analyzeCommand(depth+1, w[k:])
			} else if isDataReader(base) {
				break
			}
		}
	}

	if isShell(name) {
		for k := i + 1; k < n; k++ {
			if !strings.HasPrefix(w[k], "-") {
				s.scanString(w[k], depth+1, false)
			}
		}
	}

	if strings.Contains(first, splitMark) {
		if baseOf(before) == "canary" || after == "canary" {
			wide := widenArgs(w[i+1:])
			s.recordInvocation(false, append([]string{opaqueMark, opaqueMark, opaqueMark}, wide...)...)
			return
		}
	}

	if name == "canary" {
		direct := depth == 0 && !prefixed && !strings.Contains(first, opaqueMark)
		s.recordInvocation(direct, widenArgs(w[i+1:])...)
		return
	}

	if strings.Contains(name, opaqueMark) || maybeCanary {
		wide := widenArgs(w[i+1:])
		rv := ""
		if varName != "" {
			rv = s.resolveVar(varName)
		}
		if rv != "" && baseOf(rv) == "canary" {
			s.recordInvocation(false, wide...)
			return
		}
		if strings.Contains(first, splitMark) {
			s.recordInvocation(false, append([]string{opaqueMark, opaqueMark, opaqueMark}, wide...)...)
		} else {
			s.recordInvocation(false, wide...)
		}
	}

	if name == "xargs" || name == "parallel" {
		replace := name == "parallel"
		for k := i + 1; k < n; k++ {
			wk := w[k]
			if strings.HasPrefix(wk, "-I") || strings.HasPrefix(wk, "-J") || strings.HasPrefix(wk, "-i") || strings.HasPrefix(wk, "--replace") {
				replace = true
			}
			switch wk {
			case "-n", "-I", "-J", "-L", "-P", "-s", "-E", "-e", "-d", "-a", "-R", "-S", "-j", "--max-args", "--max-procs", "--jobs":
				k++
				continue
			}
			if strings.HasPrefix(wk, "-") {
				continue
			}
			trimmed := strings.TrimPrefix(wk, "=")
			if trimmed != "canary" && !strings.HasSuffix(wk, "/canary") {
				break
			}
			if replace {
				unknown := make([]string, 0, n-k+3)
				for range n - k + 3 {
					unknown = append(unknown, opaqueMark)
				}
				s.recordInvocation(false, unknown...)
			} else {
				wide := widenArgs(w[k+1:])
				s.recordInvocation(false, append(wide, opaqueMark, opaqueMark, opaqueMark)...)
			}
			break
		}
	}

	if !data {
		joined := ""
		if i+1 < n {
			joined = " " + strings.Join(w[i+1:], " ")
		}
		if reachRE.MatchString(joined) {
			s.bagTexts = append(s.bagTexts, joined)
		}
		if !isShell(name) {
			for k := i; k < n; k++ {
				if reachRE.MatchString(w[k]) && codeHintRE.MatchString(w[k]) {
					s.scanString(w[k], depth+1, true)
				}
			}
		}
	}

	var parts []string
	for k := i; k < n; k++ {
		t := w[k]
		if strings.Contains(t, "canary") {
			for _, p := range splitWordParts(t) {
				if data && strings.Contains(p, opaqueMark) {
					p = "?"
				}
				parts = append(parts, p)
			}
		} else if !data && (t == "{}" || t == "{"+opaqueMark+splitMark+"}"+opaqueMark+splitMark) {
			parts = append(parts, opaqueMark)
		} else if data && strings.Contains(t, opaqueMark) {
			parts = append(parts, "?")
		} else {
			parts = append(parts, t)
		}
	}
	found := 0
	for k, p := range parts {
		if strings.TrimPrefix(p, "=") == "canary" || strings.HasSuffix(p, "/canary") {
			found++
			if found > 32 {
				s.recordInvocation(false, opaqueMark)
				return
			}
			tail := parts[k+1:]
			if len(tail) > 64 {
				s.recordInvocation(false, append(append([]string(nil), tail[:64]...), opaqueMark)...)
			} else {
				s.recordInvocation(false, tail...)
			}
		}
	}
}

func (s *scanner) scanString(src string, depth int, guess bool) {
	if s.blockErr != "" {
		return
	}
	if !reachRE.MatchString(src) && !strings.ContainsAny(src, `$\`) {
		return
	}
	s.work++
	pos := 0
	s.scanUntil(src, &pos, 0, depth, guess)
}

func (s *scanner) scanUntil(sl string, sp *int, term byte, depth int, guess bool) {
	if s.blockErr != "" {
		return
	}
	if depth > maxScanDepth {
		s.fail("This command nests substitutions or shells too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands.")
		return
	}
	var words []string
	var heredocs []heredocSpec
	var hsTexts []string
	var word strings.Builder
	hasWord, quoted := false, false
	state := byte(0) // 0=unquoted, '\''=sq, '"'=dq, 'a'=ansi
	ansiFrom := 0
	parens := 0
	hdDash, hdStart, lineCode := false, 0, false
	redirExpect := false
	redirKind := ""
	wordVar := ""
	n := len(sl)

	pushWord := func() {
		w := word.String()
		if w != "" || hasWord {
			if redirExpect {
				redirExpect = false
				switch redirKind {
				case "heredoc":
					heredocs = append(heredocs, heredocSpec{delim: w, quoted: quoted, tabs: hdDash, kind: "data"})
				case "string":
					hsTexts = append(hsTexts, w)
				}
			} else {
				if wordVar != "" && len(words) == 0 && (w == opaqueMark+splitMark || w == opaqueMark) {
					w += varMark + wordVar
				}
				words = append(words, w)
			}
		}
		word.Reset()
		hasWord = false
		quoted = false
		wordVar = ""
	}

	payloadText := func(kind, text string) {
		if reachRE.MatchString(text) {
			s.analyzeCommand(depth+1, []string{":", text})
			if kind != "data" {
				s.bagTexts = append(s.bagTexts, text)
			}
		}
		if kind == "code" {
			s.scanString(text, depth+1, false)
		}
	}

	finishCommand := func(ch byte) {
		pushWord()
		redirExpect = false
		kind := "data"
		if len(words) > 0 {
			if depth == 0 {
				s.scanCommands++
			}
			s.analyzeCommand(depth, words)
			kind = commandKind(words)
		}
		if kind == "code" {
			lineCode = true
		}
		if ch == '|' && kind == "data" {
			kind = "other"
		}
		for k := hdStart; k < len(heredocs); k++ {
			heredocs[k].kind = kind
		}
		hdStart = len(heredocs)
		for _, t := range hsTexts {
			payloadText(kind, t)
		}
		hsTexts = nil
		words = nil
	}

	heredocLine := func(line string, hd heredocSpec, kind string) {
		if mentionRE.MatchString(line) {
			stripped := strings.ReplaceAll(strings.ReplaceAll(line, "canary", ""), "ibkr", "")
			if mentionRE.MatchString(stripped) {
				s.fail("A here document spells a Canary CLI name with quotes or backslashes. Write the name plainly, or write the text with a file tool.")
				return
			}
			s.analyzeCommand(depth+1, []string{":", line})
		}
		if kind != "code" && !hd.quoted && (strings.Contains(line, "$(") || strings.Contains(line, "`")) {
			s.scanString(line, depth+1, false)
		}
	}

	heredocBodies := func() {
		for _, hd := range heredocs {
			kind := hd.kind
			if lineCode {
				kind = "code"
			}
			var body strings.Builder
			acc := ""
			for *sp < n {
				nl := strings.IndexByte(sl[*sp:], '\n')
				var line string
				if nl < 0 {
					line = sl[*sp:]
					*sp = n
				} else {
					line = sl[*sp : *sp+nl]
					*sp += nl + 1
				}
				if hd.tabs {
					line = strings.TrimLeft(line, "\t")
				}
				if line == hd.delim {
					break
				}
				body.WriteString(line)
				body.WriteByte('\n')
				if strings.HasSuffix(line, `\`) {
					acc += line[:len(line)-1]
					continue
				}
				heredocLine(acc+line, hd, kind)
				acc = ""
			}
			if acc != "" {
				heredocLine(acc, hd, kind)
			}
			bodyStr := body.String()
			if kind != "data" && reachRE.MatchString(bodyStr) {
				s.bagTexts = append(s.bagTexts, bodyStr)
			}
			if kind == "code" {
				s.scanString(bodyStr, depth+1, false)
			}
		}
		heredocs = nil
		hdStart = 0
	}

	endCommand := func(ch byte) {
		s.scanOps = true
		finishCommand(ch)
		if ch == '\n' {
			if len(heredocs) > 0 {
				heredocBodies()
			}
			lineCode = false
		}
	}

	peek := func() byte {
		if *sp < n {
			return sl[*sp]
		}
		return 0
	}

	scanDollar := func(inQuotes bool) {
		nx := peek()
		if inQuotes && (nx == '\'' || nx == '"') {
			word.WriteByte('$')
			wordVar = ""
			return
		}
		switch {
		case nx == '(':
			*sp++
			s.scanOps = true
			s.scanUntil(sl, sp, ')', depth+1, guess)
			word.WriteString(opaqueMark)
			wordVar = ""
		case nx == '{':
			*sp++
			start := *sp
			s.scanUntil(sl, sp, '}', depth+1, guess)
			word.WriteString(opaqueMark)
			if inQuotes && strings.Contains(sl[start:*sp], "@") {
				word.WriteString(splitMark)
			}
			wordVar = ""
		case nx == '\'':
			*sp++
			s.scanOps = true
			state = 'a'
			ansiFrom = *sp
			wordVar = ""
		case nx == '"':
			*sp++
			state = '"'
			wordVar = ""
		case isDollarNameStart(nx):
			start := *sp
			*sp++
			if isAlnumUnder(nx) {
				for *sp < n && isAlnumUnder(sl[*sp]) {
					*sp++
				}
			}
			if word.Len() == 0 && isAlphaUnder(sl[start]) {
				wordVar = sl[start:*sp]
			} else {
				wordVar = ""
			}
			word.WriteString(opaqueMark)
			if inQuotes && sl[start] == '@' {
				word.WriteString(splitMark)
			}
		default:
			word.WriteByte('$')
			wordVar = ""
		}
	}

	redirectOp := func(ch byte) {
		s.scanOps = true
		if !quoted && digitsOnlyRE.MatchString(word.String()) {
			word.Reset()
			hasWord = false
		} else {
			pushWord()
		}
		nx := peek()
		if ch != '&' && nx == '(' {
			*sp++
			s.scanUntil(sl, sp, ')', depth+1, guess)
			word.WriteString(opaqueMark)
			hasWord = true
			return
		}
		redirKind = "file"
		switch ch {
		case '<':
			if nx == '<' {
				*sp++
				nx2 := peek()
				if nx2 == '<' {
					*sp++
					redirKind = "string"
				} else {
					hdDash = false
					if nx2 == '-' {
						*sp++
						hdDash = true
					}
					redirKind = "heredoc"
				}
			} else if nx == '&' || nx == '>' {
				*sp++
			}
		case '>':
			if nx == '>' || nx == '&' || nx == '|' {
				*sp++
			}
		case '&':
			*sp++
			if peek() == '>' {
				*sp++
			}
		}
		redirExpect = true
	}

	for *sp < n && s.blockErr == "" {
		ch := sl[*sp]
		*sp++
		if state == '\'' {
			if ch == '\'' {
				state = 0
			} else {
				word.WriteByte(ch)
			}
			continue
		}
		if state == 'a' {
			if ch == '\\' {
				if *sp < n {
					*sp++
				}
			} else if ch == '\'' {
				state = 0
				text := sl[ansiFrom : *sp-1]
				quoted = true
				hasWord = true
				wordVar = ""
				if !strings.Contains(text, `\`) {
					word.WriteString(text)
				} else {
					if len(text) <= 256 {
						word.WriteString(decodeANSIC(text))
					}
					word.WriteString(opaqueMark)
				}
			}
			continue
		}
		if state == '"' {
			switch ch {
			case '"':
				state = 0
			case '\\':
				if *sp < n {
					nx := sl[*sp]
					*sp++
					if nx != '\n' {
						word.WriteByte(nx)
					}
				}
			case '`':
				s.scanOps = true
				s.scanUntil(sl, sp, '`', depth+1, guess)
				word.WriteString(opaqueMark)
			case '$':
				scanDollar(true)
			default:
				word.WriteByte(ch)
			}
			continue
		}

		if term != 0 && ch == term {
			if term != ')' || parens == 0 {
				break
			}
		}

		switch ch {
		case '\'':
			state = '\''
			hasWord = true
			quoted = true
		case '"':
			state = '"'
			hasWord = true
			quoted = true
		case '\\':
			if *sp < n {
				nx := sl[*sp]
				*sp++
				if nx != '\n' {
					word.WriteByte(nx)
					hasWord = true
					quoted = true
				}
			}
		case ' ', '\t':
			pushWord()
		case '$':
			hasWord = true
			scanDollar(false)
			if strings.HasSuffix(word.String(), opaqueMark) {
				word.WriteString(splitMark)
			}
		case '`':
			s.scanOps = true
			hasWord = true
			s.scanUntil(sl, sp, '`', depth+1, guess)
			word.WriteString(opaqueMark + splitMark)
		case '#':
			if word.Len() == 0 && !hasWord && term != '}' {
				cstart := *sp - 1
				for *sp < n && sl[*sp] != '\n' {
					*sp++
				}
				comment := sl[cstart:*sp]
				if mentionRE.MatchString(comment) {
					s.analyzeCommand(depth+1, []string{":", comment})
				}
			} else {
				word.WriteByte('#')
				hasWord = true
			}
		case '*', '?':
			word.WriteByte(ch)
			if !guess {
				word.WriteString(opaqueMark + splitMark)
			}
			hasWord = true
		case '[':
			nx := peek()
			if guess || nx == ']' {
				word.WriteByte('[')
			} else if (word.Len() == 0 || word.String() == "[") && !hasWord && (nx == ' ' || nx == '\t' || nx == '\n' || nx == '[') {
				word.WriteByte('[')
			} else {
				word.WriteString("[" + opaqueMark)
			}
			hasWord = true
		case '{', '}':
			nx := peek()
			if word.Len() == 0 && !hasWord && (ch == '}' || nx == 0 || nx == ' ' || nx == '\t' || nx == '\n') {
				endCommand(ch)
			} else if guess {
				word.WriteByte(ch)
				hasWord = true
			} else {
				word.WriteString(string(ch) + opaqueMark + splitMark)
				hasWord = true
			}
		case '<', '>':
			redirectOp(ch)
		case '&':
			if peek() == '>' {
				redirectOp(ch)
			} else {
				endCommand(ch)
			}
		case '\n', ';', '|', '(', ')':
			if ch == '(' {
				parens++
			} else if ch == ')' && parens > 0 {
				parens--
			}
			endCommand(ch)
		default:
			word.WriteByte(ch)
		}
	}
	finishCommand(0)
}

func isAlphaUnder(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isAlnumUnder(b byte) bool {
	return isAlphaUnder(b) || (b >= '0' && b <= '9')
}

func isDollarNameStart(b byte) bool {
	if isAlnumUnder(b) {
		return true
	}
	switch b {
	case '@', '*', '#', '?', '$', '!', '-':
		return true
	}
	return false
}

func decodeANSIC(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' || i+1 >= len(text) {
			out.WriteByte(text[i])
			continue
		}
		i++
		switch text[i] {
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case '\\', '\'', '"':
			out.WriteByte(text[i])
		case 'x':
			end := min(i+3, len(text))
			var hexDigits strings.Builder
			for j := i + 1; j < end; j++ {
				c := text[j]
				if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
					hexDigits.WriteString(string(c))
				} else {
					break
				}
			}
			if hexDigits.String() != "" {
				if v, err := strconv.ParseUint(hexDigits.String(), 16, 8); err == nil {
					out.WriteByte(byte(v))
					i += len(hexDigits.String())
					continue
				}
			}
			out.WriteString(`\x`)
		default:
			out.WriteByte(text[i])
		}
	}
	return out.String()
}
