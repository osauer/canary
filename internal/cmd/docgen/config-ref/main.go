// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Config-ref emits docs/docs/reference/config.md from two kinds of
// sources:
//
//   - Struct tables (structSources): AST-parse a Go file's root struct
//     and every nested struct it references, recursively, collecting
//     each field with a toml struct tag. Dotted path, Go doc comment
//     and type become a row. Covers the TOML config plus the protection,
//     Rulebook and opportunity policy files.
//   - Environment variables: scan all .go files under the repo root
//     for comments of the form "// docgen:env NAME | description".
//     Name + the description after "|" become a row.
//
// Invoked by the Make targets docs-regen (writes the file) and docs-check
// (writes to a tempfile, diffs against the checked-in copy, fails CI
// if they drift). Convention is: add a field or env var, add the
// docgen comment in the same patch, regenerate, commit together.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	defaultOutput = "docs/docs/reference/config.md"
	envPrefix     = "// docgen:env "
)

// structSource is one generated table: a Go file, the root struct to
// walk, and the markdown framing around the emitted rows.
type structSource struct {
	Path    string // Go source file, repo-relative
	Root    string // root struct name inside that file
	Heading string // markdown H2 title
	Intro   string // paragraph rendered under the heading
}

// structSources drives the generated reference. Adding a settings
// surface is one entry here plus doc comments on the struct fields.
// The risk policy (internal/risk/constitution.go) is not a source here.
var structSources = []structSource{
	{
		Path:    "internal/config/config.go",
		Root:    "Config",
		Heading: "TOML config",
		Intro: "Config file is loaded from `$CANARY_CONFIG`, else `$XDG_CONFIG_HOME/ibkr/config.toml`, else `$HOME/.config/ibkr/config.toml`. " +
			"Every field is optional; absent fields take their documented default. Unknown keys fail the load with a targeted error. " +
			"For `[flex]`, use [Set up broker reporting](../start/reporting.md) rather than placing the token in TOML; the [generated reporting Flex reference](edge-flex.md) is the exact field authority.",
	},
	{
		Path:    "internal/daemon/protection_policy.go",
		Root:    "protectionPolicy",
		Heading: "Protection policy file",
		Intro: "Loaded from the path in `[auto_trade].policy_file` (default `~/.config/ibkr/policies/protection-policy.toml`). " +
			"The installer and each daemon start write it from Canary's defaults when it is missing (`canary policy default protection` prints the same file), headed `Canary defaults, not yet reviewed`; automatic submission and the budget governor's caps are commented placeholders for your decision. An existing file gains the keys a release adds at the next daemon start, after an exact backup; `canary policy ensure --dry-run` previews the change. " +
			"Material edits require a higher `policy_version`; cosmetic edits keep operational identity, and unknown keys fail the load. " +
			"This policy shapes protection proposals. Automatic submission requires an explicit supported pre-authorised bucket and all existing execution gates; the default grants none. " +
			"Each key is checked against its own range on load; `canary policy check` reads the values against each other, against the `[order_limits]` cap in force and against the live book ([Check a policy for plausibility](../understand/policy.md#check-a-policy-for-plausibility)).",
	},
	{
		Path:    "internal/risk/rulebook_policy.go",
		Root:    "RulebookPolicy",
		Heading: "Rulebook policy file",
		Intro: "Loaded from the path in `[rulebook].policy_file` (default `~/.config/ibkr/policies/rulebook-policy.toml`). " +
			"The installer and each daemon start write it from Canary's defaults when it is missing (`canary policy default rulebook` prints the same file); until then the compiled defaults run. " +
			"A key absent from the file follows Canary's default; the next daemon start writes that default into the file, after a backup. `canary rules policy set KEY=VALUE` edits only the keys you name, in place, and raises `policy_version`; " +
			"a material hand edit applies only with a higher `policy_version`, unknown keys and invalid values fail the load, and the policy in force stays until a valid file replaces it. " +
			"`canary rules policy` shows the limits in force; `canary policy check` reads them against each other and across the regime sets. The Rulebook is advisory; these limits never block or place an order by themselves.",
	},
	{
		Path:    "internal/daemon/opportunity_policy.go",
		Root:    "opportunityPolicy",
		Heading: "Opportunity policy file",
		Intro: "Loaded from the path in `[opportunities].policy_file` (default `~/.config/ibkr/policies/opportunity-policy.toml`). " +
			"Same envelope, reload discipline and materialization as the protection policy, except that valid `[add]` picker-band edits apply on reload without a higher `policy_version`; `canary policy default opportunity` prints Canary's defaults. " +
			"Controls option-exercise detection and eligibility; no automatic exercise is supported. Schema 2 requires all effective fields of an enabled detector. Schema 1 preserves historical zero/false omissions with diagnostics. Legacy profile and retired authority switches select no preset and grant no permission.",
	},
}

// tomlField is one row in a generated struct table.
type tomlField struct {
	Path   string // dotted TOML path, e.g. "buckets.theta_hygiene.max_dte"
	GoType string // Go type as written, e.g. "*bool"
	Doc    string // field explanation
	Help   string // complete operator explanation shared with file templates
}

// Section is everything before the last path segment ("" for a
// top-level key); Field is the last segment.
func (f tomlField) Section() string {
	if i := strings.LastIndex(f.Path, "."); i >= 0 {
		return f.Path[:i]
	}
	return ""
}

func (f tomlField) Field() string {
	if i := strings.LastIndex(f.Path, "."); i >= 0 {
		return f.Path[i+1:]
	}
	return f.Path
}

// envVar is one row in the environment variables table.
type envVar struct {
	Name string // e.g. "CANARY_SPX_MEMBERS_AUTO_REFRESH"
	Desc string // free-text description
	File string // source file the docgen comment lives in (for debugging)
}

func main() {
	output := flag.String("o", defaultOutput, "output path (- for stdout)")
	policyHelp := flag.Bool("policy-help", false, "generate policy template field explanations instead of the reference")
	root := flag.String("root", ".", "repo root to scan for // docgen:env comments")
	flag.Parse()

	tables := make([][]tomlField, len(structSources))
	for i, src := range structSources {
		rows, err := parseStructRows(filepath.Join(*root, src.Path), src.Root)
		if err != nil {
			fatal("parse %s: %v", src.Path, err)
		}
		tables[i] = rows
	}

	if *policyHelp {
		body := renderPolicyHelp(tables)
		if *output == defaultOutput {
			*output = filepath.Join(*root, "internal/daemon/policy_help_generated.go")
		}
		if *output == "-" {
			fmt.Print(body)
			return
		}
		if err := os.WriteFile(*output, []byte(body), 0o644); err != nil {
			fatal("write policy help: %v", err)
		}
		return
	}
	envs, err := scanEnvVars(*root)
	if err != nil {
		fatal("scan env vars: %v", err)
	}
	if err := validateDocumentedEnvReads(*root, envs); err != nil {
		fatal("validate env vars: %v", err)
	}

	body := render(tables, envs)

	if *output == "-" {
		os.Stdout.WriteString(body)
		return
	}
	if err := os.WriteFile(*output, []byte(body), 0o644); err != nil {
		fatal("write: %v", err)
	}
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// parseStructRows walks the AST of path starting at the root struct
// and extracts every field with a toml tag, recursively. A field whose
// (possibly pointer) type is a struct declared in the same file
// becomes a path prefix rather than a row; map[string]Struct recurses
// with a `<name>` placeholder segment.
// Returns rows sorted by (section, field).
func parseStructRows(path, root string) ([]tomlField, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	structs := map[string]*ast.StructType{}
	forEachStruct(file, func(name string, st *ast.StructType, _ *ast.CommentGroup) {
		structs[name] = st
	})
	rootStruct, ok := structs[root]
	if !ok {
		return nil, fmt.Errorf("struct %s not found in %s", root, path)
	}

	var rows []tomlField
	var walk func(st *ast.StructType, prefix string)
	walk = func(st *ast.StructType, prefix string) {
		for _, f := range st.Fields.List {
			if len(f.Names) == 0 || f.Tag == nil {
				continue
			}
			// A Legacy field reads an old location that policy ensure moves;
			// the reference lists only where a key belongs now.
			if strings.HasPrefix(f.Names[0].Name, "Legacy") {
				continue
			}
			tag := reflect.StructTag(strings.Trim(f.Tag.Value, "`"))
			name := stripOmit(tag.Get("toml"))
			if name == "" {
				continue
			}
			fieldPath := name
			if prefix != "" {
				fieldPath = prefix + "." + name
			}
			typ := f.Type
			if star, isPtr := typ.(*ast.StarExpr); isPtr {
				typ = star.X
			}
			if m, isMap := typ.(*ast.MapType); isMap {
				if valIdent, isIdent := m.Value.(*ast.Ident); isIdent {
					if child, isStruct := structs[valIdent.Name]; isStruct {
						walk(child, fieldPath+".<name>")
						continue
					}
				}
			}
			if ident, isIdent := typ.(*ast.Ident); isIdent {
				if child, isStruct := structs[ident.Name]; isStruct {
					walk(child, fieldPath)
					continue
				}
			}

			full := commentText(f.Doc)
			help := strings.TrimPrefix(full, f.Names[0].Name+" ")
			doc := firstSentence(full)
			if root == "RulebookPolicy" || root == "opportunityPolicy" {
				doc = full
			}
			rows = append(rows, tomlField{
				Path:   fieldPath,
				GoType: goTypeName(f.Type),
				Doc:    doc, Help: help,
			})
		}
	}
	walk(rootStruct, "")

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Section() != rows[j].Section() {
			return rows[i].Section() < rows[j].Section()
		}
		return rows[i].Field() < rows[j].Field()
	})
	return rows, nil
}

// forEachStruct calls fn for every named struct type in file.
func forEachStruct(file *ast.File, fn func(name string, st *ast.StructType, doc *ast.CommentGroup)) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			// Prefer the per-spec doc, fall back to the GenDecl doc
			// (Go puts the comment on GenDecl when there's exactly
			// one spec in a `type T struct {}` block).
			doc := ts.Doc
			if doc == nil {
				doc = gen.Doc
			}
			fn(ts.Name.Name, st, doc)
		}
	}
}

// stripOmit strips ",omitempty" and similar from a TOML tag.
func stripOmit(s string) string {
	if before, _, ok := strings.Cut(s, ","); ok {
		return before
	}
	return s
}

// goTypeName renders an ast.Expr type back to source-form text.
// Handles the shapes we see in the source files: identifiers, pointer,
// selector (e.g. time.Duration), map, and slice.
func goTypeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + goTypeName(t.X)
	case *ast.SelectorExpr:
		return goTypeName(t.X) + "." + t.Sel.Name
	case *ast.MapType:
		return "map[" + goTypeName(t.Key) + "]" + goTypeName(t.Value)
	case *ast.ArrayType:
		return "[]" + goTypeName(t.Elt)
	default:
		return "?"
	}
}

// commentText flattens a CommentGroup to a single line of prose,
// stripping leading "//" markers.
func commentText(cg *ast.CommentGroup) string {
	if cg == nil {
		return ""
	}
	var lines []string
	for _, c := range cg.List {
		line := strings.TrimPrefix(c.Text, "//")
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, " ")
}

// firstSentence returns the first sentence-ish chunk of s. Heuristic:
// split on ". " and return the first segment. The full Go comment
// often has multiple paragraphs of context; the reference table only
// wants the headline.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return s
}

// buildOutputDirs are the repository-root directories .gitignore keeps for
// build and scratch output. None holds hand-written source, and pages-build
// deletes and rebuilds dist/ while make -j runs this generator in docs-check.
var buildOutputDirs = map[string]bool{"bin": true, "build": true, "dist": true, "docs-html": true, "reports": true}

// agentWorktreeDir matches the gitignored agent worktrees created at the
// repository root, each a full copy of the tree.
var agentWorktreeDir = regexp.MustCompile(`^[a-z]+-[a-z]+-[0-9a-f]{6}$`)

// skipScanDir reports whether a walk from root must not descend into the
// directory at path: dependency and VCS trees, hidden directories, tmp/ and
// __pycache__/ anywhere, and the gitignored build output, integration-test
// runs and agent worktrees at the repository root. Walking dist/ raced
// pages-build.
func skipScanDir(root, path string) bool {
	if path == root {
		return false
	}
	base := filepath.Base(path)
	if base == "vendor" || base == "node_modules" || base == "tmp" || base == "__pycache__" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	run, isRun := strings.CutPrefix(rel, "test/integration/run-")
	return buildOutputDirs[rel] || isRun && !strings.Contains(run, "/") || agentWorktreeDir.MatchString(rel)
}

// scanWalk visits the files under root that skipScanDir leaves in scope. An
// entry removed between its directory listing and its visit belongs to a
// concurrent writer, not to the tracked source, so it is passed over.
func scanWalk(root string, visit func(path string) error) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			if skipScanDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		return visit(path)
	})
}

// scanEnvVars walks root for *.go files and collects every
// `// docgen:env NAME | description` comment.
func scanEnvVars(root string) ([]envVar, error) {
	var out []envVar
	err := scanWalk(root, func(path string) error {
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		// Allow long doc comments without bufio.Scanner's 64KiB cap.
		sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, envPrefix) {
				continue
			}
			rest := strings.TrimPrefix(line, envPrefix)
			parts := strings.SplitN(rest, "|", 2)
			name := strings.TrimSpace(parts[0])
			desc := ""
			if len(parts) == 2 {
				desc = strings.TrimSpace(parts[1])
			}
			if name == "" {
				continue
			}
			out = append(out, envVar{Name: name, Desc: desc, File: path})
		}
		return sc.Err()
	})
	if err != nil {
		return nil, err
	}
	// Dedup by name (in case the same env var is referenced from
	// multiple files — take the first sighting).
	seen := map[string]bool{}
	uniq := make([]envVar, 0, len(out))
	for _, e := range out {
		if seen[e.Name] {
			continue
		}
		seen[e.Name] = true
		uniq = append(uniq, e)
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i].Name < uniq[j].Name })
	return uniq, nil
}

// validateDocumentedEnvReads makes the docgen comment convention enforceable.
// It finds production os.Getenv/os.LookupEnv calls whose argument is an
// CANARY_* or broker-specific IBKR_* string literal or package constant and requires a matching
// // docgen:env row. Dynamic/test-only environment reads are outside the public
// config reference.
func validateDocumentedEnvReads(root string, documented []envVar) error {
	type sourceFile struct {
		path string
		key  string
		file *ast.File
	}

	documentedNames := make(map[string]bool, len(documented))
	for _, env := range documented {
		documentedNames[env.Name] = true
	}
	// Retired inputs may still be read solely to fail closed or preserve an
	// anti-bypass restriction. They are deliberately absent from the canonical
	// configuration reference because they are not supported aliases.
	retiredInputs := map[string]bool{
		"IBKR_AGENT_CONTEXT": true,
		"IBKR_INSTALL_DIR":   true,
	}

	consts := map[string]map[string]string{}
	var files []sourceFile
	err := scanWalk(root, func(path string) error {
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		key := filepath.Dir(path) + "|" + file.Name.Name
		if consts[key] == nil {
			consts[key] = map[string]string{}
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				values, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range values.Names {
					if i >= len(values.Values) {
						continue
					}
					lit, ok := values.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					value, err := strconv.Unquote(lit.Value)
					if err == nil {
						consts[key][name.Name] = value
					}
				}
			}
		}
		files = append(files, sourceFile{path: path, key: key, file: file})
		return nil
	})
	if err != nil {
		return err
	}

	missing := map[string]string{}
	for _, source := range files {
		ast.Inspect(source.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, pkgOK := sel.X.(*ast.Ident)
			if !pkgOK || pkg.Name != "os" || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
				return true
			}
			name := ""
			switch arg := call.Args[0].(type) {
			case *ast.BasicLit:
				if arg.Kind == token.STRING {
					name, _ = strconv.Unquote(arg.Value)
				}
			case *ast.Ident:
				name = consts[source.key][arg.Name]
			}
			if (strings.HasPrefix(name, "CANARY_") || strings.HasPrefix(name, "IBKR_")) &&
				!documentedNames[name] && !retiredInputs[name] {
				missing[name] = source.path
			}
			return true
		})
	}
	if len(missing) == 0 {
		return nil
	}
	names := make([]string, 0, len(missing))
	for name := range missing {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s (%s)", name, missing[name]))
	}
	return fmt.Errorf("undocumented production environment reads: %s", strings.Join(parts, ", "))
}

// render emits the final markdown body.
func render(tables [][]tomlField, envs []envVar) string {
	out := &strings.Builder{}
	out.WriteString("# Configuration reference\n\n")
	sourceFiles := make([]string, len(structSources))
	for i, src := range structSources {
		sourceFiles[i] = "`" + src.Path + "`"
	}
	fmt.Fprintf(out, "*Generated by `internal/cmd/docgen/config-ref`. Do not edit by hand — run `make docs-regen` after changing %s or adding/removing a `// docgen:env` comment.*\n\n",
		strings.Join(sourceFiles, ", "))

	for i, src := range structSources {
		fmt.Fprintf(out, "## %s\n\n%s\n\n", src.Heading, src.Intro)
		rows := tables[i]
		if len(rows) == 0 {
			out.WriteString("*No documented fields.*\n\n")
			continue
		}
		out.WriteString("| Section | Field | Type | Description |\n")
		out.WriteString("|---------|-------|------|-------------|\n")
		for _, f := range rows {
			section := "*(top level)*"
			if s := f.Section(); s != "" {
				section = "`[" + s + "]`"
			}
			fmt.Fprintf(out, "| %s | `%s` | `%s` | %s |\n",
				section, f.Field(), f.GoType, escapeTable(codeSpans(f.Doc)))
		}
		out.WriteString("\n")
	}

	out.WriteString("## Runtime platform settings\n\n")
	out.WriteString("Daemon-owned preferences persisted in `$XDG_STATE_HOME/ibkr/daemon.db` and changed at runtime without a restart. Feature preferences may be changed via `canary settings set <key>=<value>`, the SPA Settings tab, or `PATCH /api/settings`. ")
	out.WriteString("Setting a key to `null` clears the runtime override, and every response field carries access/source/reason metadata. ")
	out.WriteString("`trading.freeze` requires `canary settings set` from an interactive human terminal; missing, agent, and paired-device origins are rejected in disabled, paper, and live modes. ")
	out.WriteString("The runtime trading-limit keys (`trading.limits.*`) are retired: the order limits are read from `risk-policy.toml` `[order_limits]` only, and a time-bounded larger cap is a one-shot `canary policy override --control order_limits.max_order_floor_base` ([Policy](../understand/policy.md#order-limits)). ")
	out.WriteString("Ownership and semantics: `internal-docs/design/platform-settings.md`.\n\n")
	out.WriteString("| Key | Value | Class | Description |\n")
	out.WriteString("|-----|-------|-------|-------------|\n")
	for _, spec := range rpc.SettingsKeys() {
		key, grammar := spec.Key, ""
		switch spec.Kind {
		case rpc.SettingsKindBool:
			grammar = "true/false/null"
		case rpc.SettingsKindFloat:
			grammar = "number/null"
		case rpc.SettingsKindInt:
			grammar = "integer/null"
		case rpc.SettingsKindDateMap:
			key += ".<SYMBOL>"
			grammar = "YYYY-MM-DD[Tamc/Tbmo]/null"
		case rpc.SettingsKindCashSweepPriority:
			grammar = "usd_first/balanced/eur_first/null"
		case rpc.SettingsKindDateFormat:
			grammar = "us/eu/us_weekday/eu_weekday/null"
		case rpc.SettingsKindSymbolList:
			grammar = "SYM,SYM,.../[]/null"
		}
		fmt.Fprintf(out, "| `%s` | `%s` | %s | %s |\n", key, grammar, spec.Class, escapeTable(spec.Doc))
	}
	out.WriteString("\n")

	out.WriteString("## Environment variables\n\n")
	out.WriteString("Read at process startup. Override TOML config where applicable; see the per-var description for precedence rules.\n\n")

	if len(envs) == 0 {
		out.WriteString("*No documented environment variables. To document a variable, add a `// docgen:env NAME | description` comment next to its `os.Getenv` site.*\n\n")
	} else {
		out.WriteString("| Variable | Description |\n")
		out.WriteString("|----------|-------------|\n")
		for _, e := range envs {
			fmt.Fprintf(out, "| `%s` | %s |\n", e.Name, escapeTable(e.Desc))
		}
		out.WriteString("\n")
	}
	return out.String()
}

// Field comments are Go doc comments, which render backticks literally, so
// they quote commands, keys and variables instead; the Markdown reference
// shows those as code again.
var (
	quotedCommand = regexp.MustCompile(`"(canary [^"]+)"`)
	quotedKey     = regexp.MustCompile(`"([a-z][a-z0-9]*(?:_[a-z0-9]+)+)"`)
	envName       = regexp.MustCompile(`\b([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)\b`)
)

// codeSpans renders a field comment's quoted commands and keys, and its
// environment variable names, as Markdown code.
func codeSpans(s string) string {
	s = quotedCommand.ReplaceAllString(s, "`$1`")
	s = quotedKey.ReplaceAllString(s, "`$1`")
	return envName.ReplaceAllString(s, "`$1`")
}

// escapeTable escapes characters that would break a markdown table row.
func escapeTable(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// renderPolicyHelp shares the typed fields' complete descriptions with the
// operator's generated TOML. No source parsing runs in the daemon.
func renderPolicyHelp(tables [][]tomlField) string {
	var b strings.Builder
	b.WriteString("// Code generated by config-ref -policy-help; DO NOT EDIT.\n\npackage daemon\n\n")
	for i, source := range structSources {
		// prefix limits a table to the keys `canary policy show --explain`
		// prints; the config file's other sections are not policy.
		name, prefix := "", ""
		switch source.Root {
		case "RulebookPolicy":
			name = "rulebookPolicyHelp"
		case "opportunityPolicy":
			name = "opportunityPolicyHelp"
		case "protectionPolicy":
			name = "protectionPolicyHelp"
		case "Config":
			name, prefix = "tradingConfigHelp", "trading."
		default:
			continue
		}
		fmt.Fprintf(&b, "var %s = map[string]string{\n", name)
		for _, row := range tables[i] {
			if !strings.HasPrefix(row.Path, prefix) {
				continue
			}
			fmt.Fprintf(&b, "%q: %q,\n", row.Path, row.Help)
		}
		b.WriteString("}\n")
	}
	out, err := format.Source([]byte(b.String()))
	if err != nil {
		fatal("format policy help: %v", err)
	}
	return string(out)
}
