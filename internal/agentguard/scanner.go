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

// analyzeCommand records what one simple command, given as its expanded
// words, can run: every Canary CLI call it makes or may make, and the text it
// hands to a program that could run it. It recurses into wrappers, shells and
// aliases and fails closed past the depth and work bounds.
func (s *scanner) analyzeCommand(depth int, w []string) {
	if s.blockErr != "" {
		return
	}
	s.work++
	if depth > maxScanDepth || s.work > maxScanWork {
		s.fail("This command nests substitutions, shells or wrappers too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands.")
		return
	}
	i, prefixed := s.skipCommandPrefix(w)
	if i >= len(w) {
		return
	}
	cw := s.readCommandWord(w[i])
	args := w[i+1:]

	s.followAliases(depth, cw.name, args)
	if isWrapper(cw.name) {
		s.followWrapper(depth, args)
	}
	if isShell(cw.name) {
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				s.scanString(a, depth+1, false)
			}
		}
	}
	if s.recordNamedCommand(cw, args, depth == 0 && !prefixed) {
		return
	}
	if cw.name == "xargs" || cw.name == "parallel" {
		s.recordAppendedArgs(cw.name, args)
	}
	data := isDataReader(cw.name)
	if !data {
		s.collectProgramText(depth, cw.name, w[i:])
	}
	s.recordMentions(data, w[i:])
}

// skipCommandPrefix returns the index of the command word, past the shell
// keywords and variable assignments ahead of it, and whether there were
// assignments. Each assignment is noted; one with no command after it
// persists for the rest of the line.
func (s *scanner) skipCommandPrefix(w []string) (i int, prefixed bool) {
	n := len(w)
	for i < n {
		switch w[i] {
		case "if", "then", "else", "elif", "do", "while", "until", "!", "coproc":
			i++
			continue
		}
		break
	}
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
	return i, prefixed
}

// commandWord is the word a command starts with, and what is known of the
// program it names.
type commandWord struct {
	first   string // the word without its leading "=" and variable name
	name    string // its last path element
	varName string // the variable it is the value of, if that is all it is
	// before and after are the known text around an unknown part.
	before, after string
	// maybeCanary is set when the known text alone spells the CLI.
	maybeCanary bool
}

// readCommandWord splits the command word around its unknown parts and marks
// the line when any reading of it is the retired executable.
func (s *scanner) readCommandWord(word string) commandWord {
	cw := commandWord{first: strings.TrimPrefix(word, "=")}
	if before, after, ok := strings.Cut(cw.first, varMark); ok {
		cw.first = before
		cw.varName = after
	}
	cw.name = baseOf(cw.first)
	lit := cw.first
	if strings.Contains(cw.first, opaqueMark) && len(cw.first) <= 256 {
		lit = strings.ReplaceAll(cw.first, opaqueMark, "")
		lit = strings.ReplaceAll(lit, splitMark, "")
		lit = strings.ReplaceAll(lit, "*", "")
		lit = strings.ReplaceAll(lit, "?", "")
		idxFirst := strings.Index(cw.first, opaqueMark)
		idxLast := strings.LastIndex(cw.first, opaqueMark)
		cw.before = cw.first[:idxFirst]
		cw.after = strings.TrimPrefix(cw.first[idxLast+len(opaqueMark):], splitMark)
	}
	for _, cand := range []string{cw.name, baseOf(lit), baseOf(cw.before), cw.after} {
		if cand == "ibkr" {
			s.retired = true
		} else if cand == "canary" {
			cw.maybeCanary = true
		}
	}
	return cw
}

// followAliases remembers the aliases an alias command defines, and analyzes
// a command that is one of them with the alias spelled out.
func (s *scanner) followAliases(depth int, name string, args []string) {
	if name == "alias" {
		for _, a := range args {
			if aName, aVal, ok := strings.Cut(a, "="); ok && reachRE.MatchString(aVal) {
				s.aliasNames = append(s.aliasNames, aName)
				s.aliasValues = append(s.aliasValues, aVal)
			}
		}
	}
	for k := range len(s.aliasNames) {
		if name == s.aliasNames[k] {
			expanded := append(splitWordParts(s.aliasValues[k]), args...)
			s.analyzeCommand(depth+1, expanded)
		}
	}
}

// followWrapper analyzes the command a wrapper such as env or timeout may
// run. Which argument starts it depends on the wrapper's own options, so
// every candidate is analyzed, up to a bound past which the call is recorded
// as unknown.
func (s *scanner) followWrapper(depth int, args []string) {
	cands := 0
	for k, a := range args {
		t := strings.TrimPrefix(a, "=")
		base := baseOf(t)
		if base == "ibkr" {
			s.retired = true
		}
		if strings.HasPrefix(t, "-") && !strings.Contains(t, opaqueMark) {
			continue
		}
		if isWrapper(base) || isShell(base) {
			s.analyzeCommand(depth+1, args[k:])
			break
		}
		if base == "canary" || strings.Contains(base, opaqueMark) {
			cands++
			if cands > 8 {
				s.recordInvocation(false, opaqueMark)
				break
			}
			s.analyzeCommand(depth+1, args[k:])
		} else if isDataReader(base) {
			break
		}
	}
}

// recordNamedCommand records the call a command word makes when it is, or may
// be, the CLI, and reports whether that settles the command. Only a plain
// "canary" with nothing unknown in it can be a direct call.
func (s *scanner) recordNamedCommand(cw commandWord, args []string, plain bool) (settled bool) {
	split := strings.Contains(cw.first, splitMark)
	if split && (baseOf(cw.before) == "canary" || cw.after == "canary") {
		s.recordInvocation(false, append([]string{opaqueMark, opaqueMark, opaqueMark}, widenArgs(args)...)...)
		return true
	}
	if cw.name == "canary" {
		s.recordInvocation(plain && !strings.Contains(cw.first, opaqueMark), widenArgs(args)...)
		return true
	}
	if !strings.Contains(cw.name, opaqueMark) && !cw.maybeCanary {
		return false
	}
	wide := widenArgs(args)
	rv := ""
	if cw.varName != "" {
		rv = s.resolveVar(cw.varName)
	}
	if rv != "" && baseOf(rv) == "canary" {
		s.recordInvocation(false, wide...)
		return true
	}
	if split {
		s.recordInvocation(false, append([]string{opaqueMark, opaqueMark, opaqueMark}, wide...)...)
	} else {
		s.recordInvocation(false, wide...)
	}
	return false
}

// recordAppendedArgs records a CLI call that xargs or parallel completes with
// arguments read from elsewhere: unknown words follow the ones given, or,
// where input replaces a placeholder, every word is unknown.
func (s *scanner) recordAppendedArgs(name string, args []string) {
	replace := name == "parallel"
	for k := 0; k < len(args); k++ {
		a := args[k]
		if strings.HasPrefix(a, "-I") || strings.HasPrefix(a, "-J") || strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--replace") {
			replace = true
		}
		switch a {
		case "-n", "-I", "-J", "-L", "-P", "-s", "-E", "-e", "-d", "-a", "-R", "-S", "-j", "--max-args", "--max-procs", "--jobs":
			k++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		trimmed := strings.TrimPrefix(a, "=")
		if trimmed != "canary" && !strings.HasSuffix(a, "/canary") {
			break
		}
		if replace {
			unknown := make([]string, 0, len(args)-k+3)
			for range len(args) - k + 3 {
				unknown = append(unknown, opaqueMark)
			}
			s.recordInvocation(false, unknown...)
		} else {
			wide := widenArgs(args[k+1:])
			s.recordInvocation(false, append(wide, opaqueMark, opaqueMark, opaqueMark)...)
		}
		break
	}
}

// collectProgramText keeps the arguments of a program that is not a known
// reader, because it may run them, and scans each one that looks like code.
// words starts at the command word.
func (s *scanner) collectProgramText(depth int, name string, words []string) {
	joined := ""
	if len(words) > 1 {
		joined = " " + strings.Join(words[1:], " ")
	}
	if reachRE.MatchString(joined) {
		s.bagTexts = append(s.bagTexts, joined)
	}
	if isShell(name) {
		return
	}
	for _, word := range words {
		if reachRE.MatchString(word) && codeHintRE.MatchString(word) {
			s.scanString(word, depth+1, true)
		}
	}
}

// recordMentions records a call for every place the words name the CLI, with
// the words after it as its arguments. For a known reader an unknown word
// stays a plain word; elsewhere it can be anything. words starts at the
// command word.
func (s *scanner) recordMentions(data bool, words []string) {
	var parts []string
	for _, t := range words {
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

// scanUntil reads shell text from *sp up to term (0 for the end of the text)
// and analyzes every command in it, one nesting level at depth. *sp is left
// past the terminator. guess marks text that may not be shell at all, where
// glob and brace characters are kept as they are.
func (s *scanner) scanUntil(sl string, sp *int, term byte, depth int, guess bool) {
	if s.blockErr != "" {
		return
	}
	if depth > maxScanDepth {
		s.fail("This command nests substitutions or shells too deeply for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands.")
		return
	}
	r := shellReader{s: s, src: sl, pos: sp, term: term, depth: depth, guess: guess}
	for *r.pos < len(r.src) && s.blockErr == "" {
		ch := r.src[*r.pos]
		*r.pos++
		if r.quote != 0 {
			r.readQuoted(ch)
			continue
		}
		if term != 0 && ch == term {
			if term != ')' || r.parens == 0 {
				break
			}
		}
		r.readUnquoted(ch)
	}
	r.finishCommand(0)
}

// shellReader is the state of one scanUntil call: the word being built, the
// command it belongs to, and the here documents waiting for the end of the
// line. Unknown parts of a word are written as marks.
type shellReader struct {
	s     *scanner
	src   string
	pos   *int // shared with the nested readers of the same text
	term  byte
	depth int
	guess bool

	quote    byte // 0 outside quotes, '\'', '"', or 'a' inside $'...'
	ansiFrom int  // where the text of an open $'...' starts
	parens   int

	word    strings.Builder
	hasWord bool // the word exists even if it is empty
	quoted  bool // part of the word was quoted
	wordVar string
	words   []string

	redirExpect bool // the next word is the target of redirKind
	redirKind   string
	hereStrings []string
	heredocs    []heredocSpec
	hdStart     int // the first here document of the current command
	hdDash      bool
	lineCode    bool // a command on this line runs its input as code
}

// peek returns the next byte without taking it, or 0 at the end.
func (r *shellReader) peek() byte {
	if *r.pos < len(r.src) {
		return r.src[*r.pos]
	}
	return 0
}

// nested reads the text of a substitution up to term, one level deeper.
func (r *shellReader) nested(term byte) {
	r.s.scanUntil(r.src, r.pos, term, r.depth+1, r.guess)
}

// readQuoted takes one byte inside quotes: literal in single quotes, with
// escapes and expansions in double quotes. A $'...' text is decoded when its
// quote closes.
func (r *shellReader) readQuoted(ch byte) {
	switch r.quote {
	case '\'':
		if ch == '\'' {
			r.quote = 0
		} else {
			r.word.WriteByte(ch)
		}
	case 'a':
		if ch == '\\' {
			if *r.pos < len(r.src) {
				*r.pos++
			}
		} else if ch == '\'' {
			r.closeANSIC()
		}
	case '"':
		switch ch {
		case '"':
			r.quote = 0
		case '\\':
			if *r.pos < len(r.src) {
				nx := r.src[*r.pos]
				*r.pos++
				if nx != '\n' {
					r.word.WriteByte(nx)
				}
			}
		case '`':
			r.s.scanOps = true
			r.nested('`')
			r.word.WriteString(opaqueMark)
		case '$':
			r.readDollar(true)
		default:
			r.word.WriteByte(ch)
		}
	}
}

// closeANSIC adds a finished $'...' text to the word. One with escapes stays
// marked unknown beside its decoded text.
func (r *shellReader) closeANSIC() {
	r.quote = 0
	text := r.src[r.ansiFrom : *r.pos-1]
	r.quoted = true
	r.hasWord = true
	r.wordVar = ""
	if !strings.Contains(text, `\`) {
		r.word.WriteString(text)
		return
	}
	if len(text) <= 256 {
		r.word.WriteString(decodeANSIC(text))
	}
	r.word.WriteString(opaqueMark)
}

// readUnquoted takes one byte outside quotes. Operators end the command;
// expansions and globs leave marks, because the shell decides what they
// become.
func (r *shellReader) readUnquoted(ch byte) {
	switch ch {
	case '\'', '"':
		r.quote = ch
		r.hasWord = true
		r.quoted = true
	case '\\':
		if *r.pos < len(r.src) {
			nx := r.src[*r.pos]
			*r.pos++
			if nx != '\n' {
				r.word.WriteByte(nx)
				r.hasWord = true
				r.quoted = true
			}
		}
	case ' ', '\t':
		r.pushWord()
	case '$':
		r.hasWord = true
		r.readDollar(false)
		if strings.HasSuffix(r.word.String(), opaqueMark) {
			r.word.WriteString(splitMark)
		}
	case '`':
		r.s.scanOps = true
		r.hasWord = true
		r.nested('`')
		r.word.WriteString(opaqueMark + splitMark)
	case '#':
		if r.word.Len() == 0 && !r.hasWord && r.term != '}' {
			r.readComment()
		} else {
			r.word.WriteByte('#')
			r.hasWord = true
		}
	case '*', '?':
		r.word.WriteByte(ch)
		if !r.guess {
			r.word.WriteString(opaqueMark + splitMark)
		}
		r.hasWord = true
	case '[':
		r.readBracket()
	case '{', '}':
		r.readBrace(ch)
	case '<', '>':
		r.readRedirect(ch)
	case '&':
		if r.peek() == '>' {
			r.readRedirect(ch)
		} else {
			r.endCommand(ch)
		}
	case '\n', ';', '|', '(', ')':
		if ch == '(' {
			r.parens++
		} else if ch == ')' && r.parens > 0 {
			r.parens--
		}
		r.endCommand(ch)
	default:
		r.word.WriteByte(ch)
	}
}

// readComment skips a comment, whose "#" is already taken, and analyzes it as
// plain text when it names the CLI.
func (r *shellReader) readComment() {
	start := *r.pos - 1
	for *r.pos < len(r.src) && r.src[*r.pos] != '\n' {
		*r.pos++
	}
	comment := r.src[start:*r.pos]
	if mentionRE.MatchString(comment) {
		r.s.analyzeCommand(r.depth+1, []string{":", comment})
	}
}

// readBracket adds a "[", marked as a glob unless it is the test command or
// an empty pair.
func (r *shellReader) readBracket() {
	nx := r.peek()
	if r.guess || nx == ']' {
		r.word.WriteByte('[')
	} else if (r.word.Len() == 0 || r.word.String() == "[") && !r.hasWord && (nx == ' ' || nx == '\t' || nx == '\n' || nx == '[') {
		r.word.WriteByte('[')
	} else {
		r.word.WriteString("[" + opaqueMark)
	}
	r.hasWord = true
}

// readBrace ends the command at a group brace and marks any other brace as an
// expansion.
func (r *shellReader) readBrace(ch byte) {
	nx := r.peek()
	if r.word.Len() == 0 && !r.hasWord && (ch == '}' || nx == 0 || nx == ' ' || nx == '\t' || nx == '\n') {
		r.endCommand(ch)
	} else if r.guess {
		r.word.WriteByte(ch)
		r.hasWord = true
	} else {
		r.word.WriteString(string(ch) + opaqueMark + splitMark)
		r.hasWord = true
	}
}

// readDollar reads what follows a "$": a substitution, a parameter, a $'...'
// or $"..." quote, or a plain dollar sign. A word that is one bare variable
// remembers its name.
func (r *shellReader) readDollar(inQuotes bool) {
	nx := r.peek()
	if inQuotes && (nx == '\'' || nx == '"') {
		r.word.WriteByte('$')
		r.wordVar = ""
		return
	}
	switch {
	case nx == '(':
		*r.pos++
		r.s.scanOps = true
		r.nested(')')
		r.word.WriteString(opaqueMark)
		r.wordVar = ""
	case nx == '{':
		*r.pos++
		start := *r.pos
		r.nested('}')
		r.word.WriteString(opaqueMark)
		if inQuotes && strings.Contains(r.src[start:*r.pos], "@") {
			r.word.WriteString(splitMark)
		}
		r.wordVar = ""
	case nx == '\'':
		*r.pos++
		r.s.scanOps = true
		r.quote = 'a'
		r.ansiFrom = *r.pos
		r.wordVar = ""
	case nx == '"':
		*r.pos++
		r.quote = '"'
		r.wordVar = ""
	case isDollarNameStart(nx):
		start := *r.pos
		*r.pos++
		if isAlnumUnder(nx) {
			for *r.pos < len(r.src) && isAlnumUnder(r.src[*r.pos]) {
				*r.pos++
			}
		}
		if r.word.Len() == 0 && isAlphaUnder(r.src[start]) {
			r.wordVar = r.src[start:*r.pos]
		} else {
			r.wordVar = ""
		}
		r.word.WriteString(opaqueMark)
		if inQuotes && r.src[start] == '@' {
			r.word.WriteString(splitMark)
		}
	default:
		r.word.WriteByte('$')
		r.wordVar = ""
	}
}

// readRedirect reads a redirection operator starting with ch, drops the file
// descriptor number ahead of it, and expects its target as the next word. A
// process substitution is read as part of a word instead.
func (r *shellReader) readRedirect(ch byte) {
	r.s.scanOps = true
	if !r.quoted && digitsOnlyRE.MatchString(r.word.String()) {
		r.word.Reset()
		r.hasWord = false
	} else {
		r.pushWord()
	}
	nx := r.peek()
	if ch != '&' && nx == '(' {
		*r.pos++
		r.nested(')')
		r.word.WriteString(opaqueMark)
		r.hasWord = true
		return
	}
	r.redirKind = "file"
	switch ch {
	case '<':
		if nx == '<' {
			*r.pos++
			nx2 := r.peek()
			if nx2 == '<' {
				*r.pos++
				r.redirKind = "string"
			} else {
				r.hdDash = false
				if nx2 == '-' {
					*r.pos++
					r.hdDash = true
				}
				r.redirKind = "heredoc"
			}
		} else if nx == '&' || nx == '>' {
			*r.pos++
		}
	case '>':
		if nx == '>' || nx == '&' || nx == '|' {
			*r.pos++
		}
	case '&':
		*r.pos++
		if r.peek() == '>' {
			*r.pos++
		}
	}
	r.redirExpect = true
}

// pushWord ends the current word and adds it to the command, or to the
// redirection that was waiting for it.
func (r *shellReader) pushWord() {
	w := r.word.String()
	if w != "" || r.hasWord {
		if r.redirExpect {
			r.redirExpect = false
			switch r.redirKind {
			case "heredoc":
				r.heredocs = append(r.heredocs, heredocSpec{delim: w, quoted: r.quoted, tabs: r.hdDash, kind: "data"})
			case "string":
				r.hereStrings = append(r.hereStrings, w)
			}
		} else {
			if r.wordVar != "" && len(r.words) == 0 && (w == opaqueMark+splitMark || w == opaqueMark) {
				w += varMark + r.wordVar
			}
			r.words = append(r.words, w)
		}
	}
	r.word.Reset()
	r.hasWord = false
	r.quoted = false
	r.wordVar = ""
}

// endCommand ends the command at the operator ch. At the end of a line the
// waiting here documents are read.
func (r *shellReader) endCommand(ch byte) {
	r.s.scanOps = true
	r.finishCommand(ch)
	if ch == '\n' {
		if len(r.heredocs) > 0 {
			r.readHeredocs()
		}
		r.lineCode = false
	}
}

// finishCommand analyzes the words read so far as one command, and gives its
// here documents and here strings the kind of program that reads them. The
// output of a reader that is piped on goes to another program.
func (r *shellReader) finishCommand(ch byte) {
	r.pushWord()
	r.redirExpect = false
	kind := "data"
	if len(r.words) > 0 {
		if r.depth == 0 {
			r.s.scanCommands++
		}
		r.s.analyzeCommand(r.depth, r.words)
		kind = commandKind(r.words)
	}
	if kind == "code" {
		r.lineCode = true
	}
	if ch == '|' && kind == "data" {
		kind = "other"
	}
	for k := r.hdStart; k < len(r.heredocs); k++ {
		r.heredocs[k].kind = kind
	}
	r.hdStart = len(r.heredocs)
	for _, t := range r.hereStrings {
		r.analyzeHereString(kind, t)
	}
	r.hereStrings = nil
	r.words = nil
}

// analyzeHereString analyzes a here string as the input of a program of the
// given kind.
func (r *shellReader) analyzeHereString(kind, text string) {
	if reachRE.MatchString(text) {
		r.s.analyzeCommand(r.depth+1, []string{":", text})
		if kind != "data" {
			r.s.bagTexts = append(r.s.bagTexts, text)
		}
	}
	if kind == "code" {
		r.s.scanString(text, r.depth+1, false)
	}
}

// readHeredocs reads the bodies of the waiting here documents, in order. On a
// line with a shell or a wrapper every body counts as code.
func (r *shellReader) readHeredocs() {
	for _, hd := range r.heredocs {
		if r.lineCode {
			hd.kind = "code"
		}
		body := r.readHeredocBody(hd)
		if hd.kind != "data" && reachRE.MatchString(body) {
			r.s.bagTexts = append(r.s.bagTexts, body)
		}
		if hd.kind == "code" {
			r.s.scanString(body, r.depth+1, false)
		}
	}
	r.heredocs = nil
	r.hdStart = 0
}

// readHeredocBody takes the lines up to the delimiter and returns them. Each
// line is analyzed with its continuation lines joined.
func (r *shellReader) readHeredocBody(hd heredocSpec) string {
	var body strings.Builder
	acc := ""
	for *r.pos < len(r.src) {
		nl := strings.IndexByte(r.src[*r.pos:], '\n')
		var line string
		if nl < 0 {
			line = r.src[*r.pos:]
			*r.pos = len(r.src)
		} else {
			line = r.src[*r.pos : *r.pos+nl]
			*r.pos += nl + 1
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
		r.analyzeHeredocLine(acc+line, hd)
		acc = ""
	}
	if acc != "" {
		r.analyzeHeredocLine(acc, hd)
	}
	return body.String()
}

// analyzeHeredocLine analyzes a here-document line that names the CLI,
// refuses one that spells the name with quotes or backslashes, and scans the
// substitutions the shell runs in an unquoted document.
func (r *shellReader) analyzeHeredocLine(line string, hd heredocSpec) {
	if mentionRE.MatchString(line) {
		stripped := strings.ReplaceAll(strings.ReplaceAll(line, "canary", ""), "ibkr", "")
		if mentionRE.MatchString(stripped) {
			r.s.fail("A here document spells a Canary CLI name with quotes or backslashes. Write the name plainly, or write the text with a file tool.")
			return
		}
		r.s.analyzeCommand(r.depth+1, []string{":", line})
	}
	if hd.kind != "code" && !hd.quoted && (strings.Contains(line, "$(") || strings.Contains(line, "`")) {
		r.s.scanString(line, r.depth+1, false)
	}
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
