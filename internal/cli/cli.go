// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/stress"
)

// DaemonConn is the CLI's typed daemon-call surface. *dial.Conn implements
// it in production; the interface keeps command-flow tests transport-free.
type DaemonConn interface {
	Call(context.Context, string, any, any) error
	Stream(context.Context, string, any, func(json.RawMessage) error) error
}

// Env is the per-invocation context shared by every subcommand.
type Env struct {
	// HelpOnly parses offline; it must never execute a normal command.
	HelpOnly bool
	Stdout   io.Writer
	Stderr   io.Writer
	// Stdin is the interactive input used for live-write confirmation
	// prompts. Nil in tests and non-interactive helper paths.
	Stdin io.Reader
	Conn  DaemonConn
	// Origin is this process's broker-write origin classification
	// (rpc.OrderOrigin*), resolved once in cmd/canary via DetectWriteOrigin.
	// Empty classifies as agent at the daemon (fail closed).
	Origin string
	// Version is the running CLI version stamped by cmd/canary. Empty in
	// renderer tests and local-only helper paths that do not need parity
	// checks against the daemon.
	Version string
	// Color is true when ANSI color escapes should be emitted on Stdout.
	// Computed once in main.go via ShouldColor(Stdout) so renderers don't
	// re-syscall stat() per value. Defaults to false in tests (Stdout is
	// usually a *bytes.Buffer), keeping golden-substring assertions stable.
	Color bool
	// jsonErrors is set by Run when the invocation asks for --json before "--",
	// so fail() emits a machine-readable JSON error envelope on Stderr.
	jsonErrors bool
}

// CommandFunc is the signature implemented by every subcommand handler.
type CommandFunc func(ctx context.Context, env *Env, args []string) int

// Run dispatches the subcommand named by cmd. Returns the process exit code.
//
// Args are reordered so all flags come before positional arguments — Go's
// flag package stops at the first non-flag token, but users naturally write
// the first form rather than the second:
//
//	canary technical AAPL --json
//	canary technical --json AAPL
//
// On an unknown subcommand we print the full top-level usage to stderr,
// not just the bare hint, so a user who typo'd or guessed wrong sees the
// real list of verbs immediately. Pattern matches git/kubectl/gh.
func Run(ctx context.Context, env *Env, cmd string, args []string) int {
	c, ok := lookupCommand(cmd)
	if !ok || c.Fn == nil {
		fmt.Fprintf(env.Stderr, "%s: unknown subcommand %q\n\n", productidentity.Executable, cmd)
		PrintUsage(env.Stderr)
		return 2
	}
	hoisted := hoistFlagsForCommand(c.Name, args)
	if env != nil && hasJSONFlag(hoisted) {
		cloned := *env
		cloned.jsonErrors = true
		env = &cloned
	}
	return c.Fn(ctx, env, hoisted)
}

func hasJSONFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--json" || a == "-json" || a == "--json=true" || a == "-json=true" {
			return true
		}
	}
	return false
}

// parseExit converts a *flag.FlagSet.Parse error into a process exit code.
// flag.ErrHelp means --help was passed and Usage already ran cleanly → 0;
// any other parse error → 2 (matches Go's default ExitOnError behavior).
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func helpArg(arg string) bool {
	switch arg {
	case "help", "--help", "-h", "-help":
		return true
	default:
		return false
	}
}

// positionalHelp lists the commands whose handler reads a first argument of
// `help` as a request for help, and whether `help ACTION` prints that action's
// help too.
var positionalHelp = map[string]bool{
	"policy": true, "recon": true, "reporting": true,
	"opportunities": false, "order": false, "proposals": false, "settings": false, "strategies": false,
}

// HelpInvocation reports whether rest asks cmd for help in a form its handler
// answers without the daemon: a help flag anywhere, "help" alone, or "help
// ACTION" where the usage offers it ("canary policy help override").
// cmd/canary checks it before dialling, so asking for help never starts the
// daemon.
func HelpInvocation(cmd string, rest []string) bool {
	for _, a := range rest {
		if a == "--help" || a == "-h" || a == "-help" {
			return true
		}
	}
	if len(rest) == 0 || rest[0] != "help" {
		return false
	}
	withAction, ok := positionalHelp[cmd]
	return ok && (len(rest) == 1 || withAction && len(rest) == 2)
}

func printCommandUsage(env *Env, name string) int {
	fs := flagSet(env, name)
	fs.Usage()
	return 0
}

// hoistFlagsForCommand moves -flag and --flag tokens (and their values, if
// separate) to the front of the slice while preserving relative order on each
// side. Long-form `--flag=value` is treated as a single token, and `--` ends
// flag hoisting so trailing tokens stay untouched.
func hoistFlagsForCommand(cmdName string, in []string) []string {
	flags, positional := []string{}, []string{}
	skipNext := false
	for i, a := range in {
		if skipNext {
			skipNext = false
			flags = append(flags, a)
			continue
		}
		if a == "--" {
			positional = append(positional, in[i:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			// Detect "--flag value" (value on next token) vs "--flag=value".
			if !strings.Contains(a, "=") && i+1 < len(in) && (!strings.HasPrefix(in[i+1], "-") || in[i+1] == "-") {
				if isValueFlag(cmdName, a) {
					skipNext = true
				}
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}

// isValueFlag reports whether cmdName's flag takes a value. A flag means
// different things to different commands (--days is a bool on edge and a number
// on calendar), so the command's own catalog entry decides; a flag missing from
// it is judged by any command that lists it.
func isValueFlag(cmdName, name string) bool {
	name, _, _ = strings.Cut(strings.TrimLeft(name, "-"), "=")
	elsewhere := false
	for _, cmd := range Catalog() {
		for _, f := range cmd.Flags {
			if f.Name != name {
				continue
			}
			if cmd.Name == cmdName {
				return f.TakesValue
			}
			elsewhere = elsewhere || f.TakesValue
		}
	}
	return elsewhere
}

func outputColumns(w io.Writer) int {
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err == nil && n >= 40 {
			return n
		}
	}
	f, ok := w.(*os.File)
	if !ok {
		return 0
	}
	ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws == nil || ws.Col < 40 {
		return 0
	}
	return int(ws.Col)
}

// runWatch is the one shared polling loop retained for account and position
// views. Feature-specific streaming commands were retired in v3.
func runWatch(ctx context.Context, env *Env, rate time.Duration, label string, render func(io.Writer) int) int {
	if rate <= 0 {
		rate = time.Second
	}
	ticker := time.NewTicker(rate)
	defer ticker.Stop()
	first := true
	lastErr := 0
	for {
		var buf bytes.Buffer
		if code := render(&buf); code != 0 {
			if first {
				_, _ = env.Stdout.Write(buf.Bytes())
				return code
			}
			lastErr = code
		} else {
			lastErr = 0
			if isTerminal(env.Stdout) {
				fmt.Fprint(env.Stdout, "\x1b[2J\x1b[H")
			} else if !first {
				fmt.Fprintln(env.Stdout, env.dim(strings.Repeat("─", 60)))
			}
			_, _ = env.Stdout.Write(buf.Bytes())
			if isTerminal(env.Stdout) {
				fmt.Fprintf(env.Stdout, "  %s · refresh every %s · Ctrl-C to stop\n", env.dim(label), rate)
			}
			first = false
		}
		select {
		case <-ctx.Done():
			return lastErr
		case <-ticker.C:
		}
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// Command bundles a subcommand's name, one-line summary, optional usage
// example, and handler. One slice — single source of truth for both the
// dispatcher and the help table. "status" is listed first because users
// hitting any other command without a healthy gateway will be redirected
// here by the gateway_unavailable hint.
type Command struct {
	Name    string
	Summary string
	Usage   string // optional one-line usage example shown in `canary X --help`
	Fn      CommandFunc
}

// commands is populated in init() to break the package-init cycle that
// would otherwise form: var → handler → flagSet → lookupCommand → var.
// Order is load-bearing for the help table (status first).
var commands []Command

func init() {
	commands = []Command{
		{"status", "Check Canary and the broker connection", "canary status [--details] [--json]", runStatus},
		{"data", "Check data availability and freshness", "canary data health [--offset N --limit N --revision ID] [--json] | canary data check [--json]", runData},
		{"account", "Account summary snapshot (NLV, BP, cash, margin, daily P&L)", "canary account [--watch --rate 1s] [--json] | canary account --settlement-probe --json | canary account --currency-settlement-probe --json", runAccount},
		{"positions", "List open stock, option, bill and bond positions", "canary positions [--symbol SYM] [--type stk|opt] [--sort alpha|pnl|value] [--quotes] [--by underlying] [--watch --rate 1s] [--json]", runPositions},
		{"strategies", "Group option legs and close, reduce or add to them, or open a debit spread, as one guaranteed combo", "canary strategies list [--json] | canary strategies close ID REVISION [--limit PRICE] [--submit] | canary strategies reduce ID REVISION --units N [--limit PRICE] [--submit] | canary strategies add ID REVISION --units N [--limit PRICE] [--submit] | canary strategies spreads < request.json | canary strategies spread-plan < request.json | canary strategies open --units N [--limit DEBIT] [--submit] < legs.json", runStrategies},
		{"portfolio", "Signed allocation by asset class and GICS sector, with coverage; plan reads the next portfolio action", "canary portfolio [plan] [--json]", runPortfolio},
		{"market", "Observed quotes, price history and a daily price/breadth/volume tape", "canary market [--symbol SYMBOL --range 1D] [--json] | canary market tape [--history] [--before YYYY-MM-DD] [--sessions 5] [--explain] [--json] | canary market read [--json]", runMarket},
		{"technical", "Trend, relative strength, ATR, and liquidity from daily bars", "canary technical SYM[,SYM...] [--benchmark SPY] [--market us|de|uk|hk|sg] [--json]", runTechnical},
		{"locks", "Keep hedges and core holdings, every contract of the name, out of every bulk or automatic reduction; places no orders", "canary locks list [--json]\ncanary locks lock|unlock SYMBOL [--con-id ID] [--role hedge|core] [--expected-revision N] [--request-id ID] [--json]\ncanary locks automatic-list --json\ncanary locks automatic-update --json < request.json", runLocks},
		{"watchlist", "View and edit your saved watchlist; no orders or risk-limit changes", "canary watchlist list [--json]\ncanary watchlist add|remove SYMBOL [--con-id ID] [--expected-revision N] [--request-id ID] [--json]\ncanary watchlist replace --spec PATH|- [--json]", runWatchlist},
		{"add", "Plan a stock addition or opening and review it through existing order confirmation", "canary add plan|preview SYMBOL --currency CCY --limit PRICE (--quantity N|--max) [--con-id ID] [--stop-price PRICE] [--json] | canary add search PATTERN [--json] | canary add market [--json] < request.json | canary add call-plan [--json] < request.json", runAdd},
		{"setups", "Review volume signals, find standard call options and check prices after entry; no orders or risk-limit changes", "canary setups evaluate --spec PATH|- --symbol SYMBOL [--con-id ID] [--at RFC3339] [--json]\ncanary setups options --symbol SYMBOL --con-id ID [--expiry YYYYMMDD] [--strike N] [--json]\ncanary setups coverage [--session YYYY-MM-DD] [--symbol SYMBOL] [--json]\ncanary setups markouts [--order-ref REF] [--since YYYY-MM-DD] [--symbol SYMBOL] [--json]", runSetups},
		{"chains", "Daily option-chain snapshots the recorder kept: coverage per run and a CSV export of quotes, IV, greeks and open interest", "canary chains recorded [--symbol SYM] [--date YYYY-MM-DD] [--limit N] [--json|--csv]", runChains},
		{"calendar", "Official exchange sessions, holidays, early closes, and coverage bounds", "canary calendar [--market us|us-options|de|uk|jp|hk|sg|au|cn] [--date YYYY-MM-DD] [--at RFC3339] [--days N] [--symbol SYMBOL] [--json]", runCalendar},
		{"macro", "Public economic calendar, official publications and source coverage", "canary macro [--window-start DATE --window-end DATE] [--details] [--json]", runMacro},
		{"regime", "Detailed broad-market regime across volatility, credit, funding, FX, gamma, and breadth", "canary regime [--explain] [--json [--view full|monitor] [--profiles]]", runRegime},
		{"stress", "Portfolio stress with margin, exposure, concentration, options, protection, and source evidence", "canary stress [--details] [--json]", runStress},
		{"mandate", "Mandate: the book's loss measure against the maximum loss, its volatility as the 1-day swing, what drives it, gap and index stresses, and whether additions are open", "canary mandate [--refresh] [--json]", runMandate},
		{"core", "Core sleeve target: the month's trend and volatility decision, the target shares, the holding, the band and what the rule would trade; live, the month's row waiting for your confirmation and the last decision. Reads only", "canary core [--refresh] [--json]\ncanary core resolve [--isin ISIN] [--currency CCY] [--json]", runCore},
		{"strategy-one", "Strategy one's screen: the watch list of strong names, the leading set, the names that left, the entry plans sized at the regime gate's scale and the open names' adds and exits. Holds no risk allocation yet, so its plans buy nothing. Reads only", "canary strategy-one [--json]", runStrategyOne},
		{"strategy", "A registered strategy's target by its id in the strategy register: its month's decision, target, paper position and what its rule would trade, in the core's shape; with --replay, its rule run over the month-ends FROM TO on the daemon's own history, the table the lab's `replay-compare` reads; read-only, no orders", "canary strategy ID [--refresh] [--json] | canary strategy ID --replay FROM TO [--json]", runStrategy},
		{"brief", "Combined post- and pre-trade operator brief with disclosed source degradation", "canary brief [--details] [--json]", runBrief},
		{"edge", "Review past trading decisions using broker records; replay long-option exit rules over your own option trades; replay the level rule for a losing call on the stock's five-minute bars; count each forward test's decisions", "canary edge [--details] [--window 90d|365d] [--horizon 1|5|20] [--limit N] [--change ID] [--option ID] [--option-offset N] [--option-limit N] [--all-options] [--json] | canary edge replay [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--rules A,B,C,D,loss_exit,...] [--json] | canary edge levels [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--every-session] [--days] [--json] | canary edge tests [RULE] [--all] [--json]", runEdge},
		{"scorecard", "Score past decisions per strategy against the underlying's own history, with sequential evidence and gates", "canary scorecard [--sleeve S] [--horizon 5|10|21] [--limit N] [--json]", runScorecard},
		{"short-interest", "Screen FINRA short positions across US equities", "canary short-interest screen [--listed-only] [--min-average-volume SHARES] [--min-days-to-cover N] [--min-price USD] [--min-avg-dollar-volume-20d USD] [--sort-by FIELD] [--sort-dir asc|desc] [--limit N] [--exclude SYMBOL,...] [--json]", runShortInterest},
		{"lending", "Read lending income, borrowing fees and stock market context", "canary lending screen [--min-rate PERCENT] [--min-price USD] [--min-avg-dollar-volume-20d USD] [--min-high-dates N] [--sort-by FIELD] [--sort-dir asc|desc] [--limit N] [--exclude SYMBOL,...] [--json] | canary lending market --symbols SYMBOL,... [--json] | canary lending rates --symbols SYMBOL,... [--json] | canary lending fees [--window 90d|365d] [--from YYYY-MM-DD --to YYYY-MM-DD] [--con-id ID] [--limit N] [--cursor CURSOR] [--fingerprint ID] [--json]", runLending},
		{"rules", "Advisory daily trading rule checklist, hardest breach first, against limits you can set", "canary rules [--all] [--symbol SYM] [--json] | canary rules history [--since YYYY-MM-DD|RFC3339] [--until YYYY-MM-DD|RFC3339] [--rule ID] [--limit N] [--json] | canary rules policy [--json] | canary rules policy set KEY=VALUE… [--file PATH] | canary rules policy reset KEY…|--all [--file PATH]", runRules},
		{"policy", "Every policy and setting in force, capital/drawdown state, plausibility check, overrides (human-only writes)", "canary policy show [SECTION] [--explain] [--json] | canary policy check [--offline] [--config PATH] [--json] | canary policy capital-event deposit|withdrawal [--amount F] [--effective-at TIME] [--note S] | canary policy capital-event reconcile [--report ID] | canary policy override --control KEY --reason S --hours N | canary policy reset-drawdown --reason S | canary policy correct-peak (--from-statements|--peak F) --reason S | canary policy default rulebook|protection|opportunity|constitution | canary policy ensure [--dry-run|--apply-plan FILE] [--config PATH] [--json]", runPolicy},
		{"recon", "Post-trade reconciliation: broker statement flows vs the declared capital ledger", "canary recon show [--refresh] [--json] | canary recon backtest [--refresh] [--json] | canary recon equity [--since YYYY-MM-DD|RFC3339] [--until YYYY-MM-DD|RFC3339] [--limit N] [--json] | canary recon dismiss --line ID --reason S", runRecon},
		{"reporting", "IBKR statement reporting status, performance series and execution costs for Recon and Edge", "canary reporting status|performance|fx|costs [--json]", runReporting},
		{"proposals", "Review proposals to close or reduce positions", "canary proposals status|refresh|list|preview|prepare|prepared-status|prepare-bundle|submit-bundle|bundle-status|submit|reduce|request-stop|ignore|veto|queue [--json]", runProposals},
		{"opportunities", "Review option exercise opportunities", "canary opportunities status|refresh|list|preview|exercise|exercises|reconcile-exercise|ignore [--json]", runOpportunities},
		{"trading", "Check trading permissions and what blocks orders", "canary trading status [--json]", runTrading},
		{"settings", "View settings and change supported preferences", "canary settings show [--json] | canary settings set <supported-key>=<value> [--json]", runSettings},
		{"staging", "Stage an order in TWS for you to transmit there, see what is staged, or switch staging on or off", "canary staging [status] [--json] | canary staging on|off|clear [--json] | canary staging order buy|sell SYMBOL QTY --limit PRICE [--expiry YYYY-MM-DD --strike K --right C|P [--class CLASS]] [--review] [--market us|de|uk] [--exchange X] [--primary X] [--currency CCY] [--json]", runStaging},
		{"orders", "Read current-context local order lifecycle state without transmitting orders", "canary orders open [--json] | canary orders history [--since YYYY-MM-DD|RFC3339] [--until YYYY-MM-DD|RFC3339] [--limit N] [--event-limit N] [--json]", runOrders},
		{"order", "Preview, place, change, cancel or check orders", "canary order preview buy|sell SYMBOL QTY [--limit PRICE|--order-type TRAIL --trail-percent PCT] [--json] | canary order preview buy|sell SYMBOL YYYYMMDD C|P STRIKE QTY [flags] | canary order preview buy|sell ISIN|CUSIP FACE --type BOND|BILL --currency CCY [--json] | canary order status ID [--json] | canary order place --preview-token TOKEN [--json] | canary order modify ID --preview-token TOKEN [--json] | canary order cancel ID [--json] | canary order tws-cancel PERM_ID [--terms JSON] [--request-id ID] [--json] | canary order tws-modify PERM_ID --quantity N --limit PRICE [--terms JSON] [--request-id ID] [--json]", runOrder},
		{"app", "Run the paired mobile app", "canary app [--addr HOST:PORT] | canary app pair", nil},                                                                               // dispatched in cmd/canary/main.go — long-lived app server
		{"mcp", "Run Canary’s connection for AI assistants (MCP)", "canary mcp", nil},                                                                                              // dispatched in cmd/canary/main.go — long-lived stdio server
		{"daemon", "Run the background broker connection (usually starts automatically)", "canary daemon [--foreground] [--config PATH] [--socket PATH] [--log PATH|stderr]", nil}, // dispatched in cmd/canary/main.go — long-lived daemon
		{"setup", "Set up an AI assistant, the mobile app or broker statements", "canary setup [claude-desktop|app|reporting]", nil},                                               // dispatched in cmd/canary/main.go — local setup workflow
		{"update", "Install the latest Canary release", "canary update [--check] [--force] [--restart|--no-restart]", nil},                                                         // dispatched in cmd/canary/main.go — no daemon contact
		{"restart", "Restart Canary and any running mobile app server", "canary restart [--app] [--force] [--timeout 15s] [--json]", nil},                                          // dispatched in cmd/canary/main.go — process management
		{"stop", "Stop Canary and the mobile app server", "canary stop [--app] [--daemon] [--force] [--timeout 15s] [--yes] [--json]", nil},                                        // dispatched in cmd/canary/main.go — process management
		{"feedback", "Compose a redacted bug report and the GitHub link that files it; sends nothing", "canary feedback [--surface cli|mcp|app|install] [--error TEXT] [--json]", runFeedback},
		{"version", "Print version, commit, build date", "canary version", nil}, // version is handled in cmd/canary/main.go before dispatch
	}
	for i := range commands {
		commands[i].Usage = strings.ReplaceAll(commands[i].Usage, "canary ", productidentity.Executable+" ")
	}
}

// lookupCommand returns the Command with the given name. n=7, scan is fine
// and avoids the package-init cycle a map var would create (commands →
// handler → flagSet → map → commands).
func lookupCommand(name string) (Command, bool) {
	for _, c := range commands {
		if c.Name == name {
			return c, true
		}
	}
	return Command{}, false
}

// IsKnown reports whether name is a registered subcommand. Used by
// cmd/canary to skip the daemon autospawn for typos and unknown commands —
// otherwise "canary nonsense" would spawn the daemon just to fail with
// "unknown subcommand", which is wasteful and confusing if it tips a
// dormant install into a long startup.
func IsKnown(name string) bool {
	_, ok := lookupCommand(name)
	return ok
}

// Commands returns the registered subcommand entries in declaration order.
// Exported so the MCP server's parity test can assert that every CLI command
// has an MCP tool counterpart (or is on the documented exclude list).
func Commands() []Command {
	out := make([]Command, len(commands))
	copy(out, commands)
	return out
}

// PrintUsage writes the top-level help text. Commands are listed under their
// catalog group, in registry order inside each one, so "status" stays the
// first line. The listing shows the catalog's short form and the full summary
// stays in "canary <subcommand> --help" — a flat list of 36 long summaries
// wraps into a wall on an 80-column terminal.
func PrintUsage(w io.Writer) {
	renderUsage(&Env{Stdout: w, Color: ShouldColor(w)})
}

// flagSet builds a *flag.FlagSet wired to the env's writers and equipped
// with a custom Usage that matches the top-level help style. Parse errors
// go to stderr; the Usage output (triggered by --help, after flags are
// registered) goes to stdout.
func flagSet(env *Env, name string) *commandFlagSet {
	summary, usage := helpDescription(name)
	return describedFlagSet(env, name, summary, usage)
}

// describedFlagSet also gives nested commands the standard help presentation.
func describedFlagSet(env *Env, name, summary, usage string) *commandFlagSet {
	fs := flag.NewFlagSet(productidentity.Executable+" "+name, flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	fs.Usage = func() { renderCommandHelp(env, fs, name, summary, usage) }

	return &commandFlagSet{FlagSet: fs, helpOnly: env.HelpOnly}
}

type commandFlagSet struct {
	*flag.FlagSet
	helpOnly bool
}

func (fs *commandFlagSet) Parse(args []string) error {
	if err := fs.FlagSet.Parse(args); err != nil {
		return err
	}
	if fs.helpOnly {
		err := errors.New("help flag was consumed as an argument; use --help by itself")
		fmt.Fprintln(fs.Output(), err)
		return err
	}
	return nil
}

// printJSON writes obj as indented JSON, returning a non-zero exit code if
// marshal fails (which would indicate a programming error).
func printJSON(env *Env, obj any) int {
	return printJSONTo(env, env.Stdout, obj)
}

// printJSONTo is printJSON with an explicit destination writer. Used by
// renderers that emit to a buffer (watch loop) before flushing to stdout.
func printJSONTo(env *Env, out io.Writer, obj any) int {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(obj); err != nil {
		fmt.Fprintf(env.Stderr, "%s: encode json: %v\n", productidentity.Executable, err)
		return 1
	}
	return 0
}

// fail writes a friendly error line and returns code 1. If the underlying
// message looks like a gateway-unavailable error from the daemon, an extra
// hint line is appended pointing the user at `canary status`. The hint
// covers both common cases — a missing/down gateway AND a freshly-spawned
// daemon whose handshake hasn't completed — without being prescriptive.
type jsonErrorEnvelope struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
	Hint  string `json:"hint,omitempty"`
}

func fail(env *Env, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	if env != nil && env.jsonErrors {
		envelope := jsonErrorEnvelope{Error: msg}
		if isGatewayUnavailable(msg) {
			envelope.Code = "gateway_unavailable"
			gateway := "start IB Gateway"
			if strings.Contains(msg, "OpenD") {
				gateway = "start OpenD and log in"
			}
			envelope.Hint = fmt.Sprintf("run `%s status` to see whether the daemon is still connecting or the gateway is down (%s; details are in %s)", productidentity.Executable, gateway, dial.DisplayPath(dial.DefaultLogPath()))
		}
		_ = json.NewEncoder(env.Stderr).Encode(envelope)
		return 1
	}
	fmt.Fprintf(env.Stderr, "%s: %s\n", productidentity.Executable, msg)
	if isGatewayUnavailable(msg) {
		fmt.Fprintf(env.Stderr, "  hint: run `%s status` to see whether the daemon is still\n", productidentity.Executable)
		fmt.Fprintln(env.Stderr, "        connecting (retry in a few seconds) or the gateway is")
		gateway := "start IB Gateway"
		if strings.Contains(msg, "OpenD") {
			gateway = "start OpenD and log in"
		}
		fmt.Fprintf(env.Stderr, "        down (%s; details are in %s).\n", gateway, dial.DisplayPath(dial.DefaultLogPath()))
	}
	return 1
}

// isGatewayUnavailable matches the error.Code prefix the daemon emits for
// CodeGatewayUnavailable. Kept loose because the message arrives flattened.
func isGatewayUnavailable(msg string) bool {
	return strings.Contains(msg, "gateway_unavailable")
}

// failUnexpectedArgs rejects a stray positional argument with the command's
// usage on top of the error line, suggesting the "--" spelling when the
// argument names a defined flag — `canary restart app` should teach `--app`,
// not dead-end. Returns 2, the usage-error exit shared with parseExit.
func failUnexpectedArgs(env *Env, fs *commandFlagSet) int {
	arg := fs.Arg(0)
	fmt.Fprintf(env.Stderr, "%s: unexpected argument %q", fs.Name(), arg)
	if name := strings.TrimLeft(arg, "-"); name != "" && fs.Lookup(name) != nil {
		fmt.Fprintf(env.Stderr, " (did you mean --%s?)", name)
	}
	fmt.Fprintln(env.Stderr)
	fmt.Fprintln(env.Stderr)
	fs.Usage()
	return 2
}

// formatMoneyCcy renders a money amount with the right currency prefix.
// Symbols ($, €, £, ¥) for the common cases; the 3-letter ISO code as a
// prefix for everything else, each followed by one space. Empty currency
// falls back to "$", the USD default.
func formatMoneyCcy(v float64, ccy string) string {
	prefix := stress.MoneyPrefix(ccy)
	if v == 0 {
		// Em-dash placeholder; width matches the legacy "$         —"
		// when prefix is "$ " (length 2) so existing tables don't shift.
		return prefix + "        —"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	out := prefix + moneyFigure(v, ccy)
	if neg {
		return "-" + out
	}
	return out
}

// moneyFigure is the grouped absolute amount in the currency's own minor
// units: "1,234.56" for most currencies, "1,234" for yen and won.
func moneyFigure(abs float64, ccy string) string {
	decimals := rpc.CurrencyDecimals(ccy)
	s := strconv.FormatFloat(abs, 'f', decimals, 64)
	intPart, frac, _ := strings.Cut(s, ".")
	if frac != "" {
		frac = "." + frac
	}
	return groupThousands(intPart) + frac
}

// formatMoneyBare renders the amount with no currency prefix at all.
// Use this when the currency is already named on the same line (e.g.
// the Portfolio block in `canary positions` shows "Dollar delta X USD"
// and the X should be currency-neutral).
func formatMoneyBare(v float64) string {
	if v == 0 {
		return "         —"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	s := fmt.Sprintf("%.2f", v)
	dot := strings.IndexByte(s, '.')
	intPart, frac := s[:dot], s[dot:]
	out := groupThousands(intPart) + frac
	if neg {
		return "-" + out
	}
	return out
}

func groupThousands(s string) string {
	n := len(s)
	if n <= 3 {
		return s
	}
	var out strings.Builder
	for i, r := range s {
		if i > 0 && (n-i)%3 == 0 {
			out.WriteString(",")
		}
		out.WriteString(string(r))
	}
	return out.String()
}

// formatTimeShort returns "HH:MM:SS Z" suitable for status lines.
func formatTimeShort(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format("15:04:05 MST")
}

// dataTypeBadge surfaces non-live data clearly. On the happy path (live or
// empty) it returns the empty string — the badge is signal only when data
// is delayed/frozen and the user needs to know. Tinted yellow when color
// is enabled so it pops above the table without needing the ⚠ glyph to do
// all the work.
func (e *Env) dataTypeBadge(dt string) string {
	if rpc.IsLiveDataType(dt) {
		return ""
	}
	return e.yellow("data=" + dt + " ⚠")
}

// suffixBadge prefixes the badge with `  ·  ` when present, returning the
// empty string otherwise. Callers can append this to a header line without
// trailing whitespace on the live path.
func (e *Env) suffixBadge(dt string) string {
	b := e.dataTypeBadge(dt)
	if b == "" {
		return ""
	}
	return "  ·  " + b
}

// colorBySign wraps s with the env's red/green/dim color based on v.
// Centralises the sign→color rule shared by the money / P&L / day-change
// / Greeks formatters. signMode picks how zero is treated:
//
//	signNeg  — only negative is colored (red); zero/positive plain;
//	           equal-zero is dim. Used by money displays where positive is
//	           the resting state.
//	signPnL  — negative red, positive green, zero dim. Used by P&L,
//	           DayChange, Greeks delta — anywhere both directions matter.
func (e *Env) colorBySign(v float64, s string, mode signMode) string {
	switch mode {
	case signNeg:
		if v < 0 {
			return e.red(s)
		}
		if v == 0 {
			return e.dim(s)
		}
		return s
	case signPnL:
		if v > 0 {
			return e.green(s)
		}
		if v < 0 {
			return e.red(s)
		}
		return e.dim(s)
	}
	return s
}

type signMode int

const (
	signNeg signMode = iota // negative red, positive plain, zero dim
	signPnL                 // positive green, negative red, zero dim
)

// formatMoneyNegCcyRight is formatMoneyNegCcy with right-alignment
// padding to w visible cells, preserving the color wrap. Padding is
// applied before the ANSI wrap so column alignment holds regardless of
// color state. Used by the account renderer so a column of mixed
// magnitudes ("€ 5,968.85" vs "€ 992,841.68") reads as a single column.
func (e *Env) formatMoneyNegCcyRight(v float64, ccy string, w int) string {
	s := formatMoneyCcy(v, ccy)
	if pad := w - visibleLen(s); pad > 0 {
		s = strings.Repeat(" ", pad) + s
	}
	return e.colorBySign(v, s, signNeg)
}

// formatPnLCcyRight is formatPnLRight with a currency prefix attached
// (using the same prefix table as formatMoneyCcy). For account-level
// P&L lines where the base currency belongs next to every figure for
// non-USD accounts. Width counts visible cells of the full prefix+value.
func (e *Env) formatPnLCcyRight(v float64, ccy string, width int) string {
	s := formatMoneyCcyForPnL(v, ccy)
	if pad := width - visibleLen(s); pad > 0 {
		s = strings.Repeat(" ", pad) + s
	}
	return e.colorBySign(v, s, signPnL)
}

// formatMoneyCcyForPnL is formatMoneyCcy without the zero-as-em-dash
// branch — for sign-coloured P&L lines a value of exactly zero is a
// real result ("flat day") and must render as a number, not a dash.
// The em-dash for "no data" is reserved for nil pointers handled by
// the *Ptr* wrappers.
func formatMoneyCcyForPnL(v float64, ccy string) string {
	prefix := stress.MoneyPrefix(ccy)
	neg := v < 0
	abs := v
	if neg {
		abs = -v
	}
	out := prefix + moneyFigure(abs, ccy)
	if neg {
		return "-" + out
	}
	return out
}

// formatSignedGrouped renders v with a leading sign and the integer
// part separated by commas, at the given decimal precision. Use for
// non-money numeric values (effective delta, gamma, vega) where the
// magnitude can run into 4-5 digits — bare `%+.Nf` is harder to read
// at a glance than `+30,572.9`.
func formatSignedGrouped(v float64, decimals int) string {
	neg := v < 0
	abs := v
	if neg {
		abs = -v
	}
	s := fmt.Sprintf("%.*f", decimals, abs)
	dot := strings.IndexByte(s, '.')
	var intPart, frac string
	if dot >= 0 {
		intPart, frac = s[:dot], s[dot:]
	} else {
		intPart, frac = s, ""
	}
	sign := "+"
	if neg {
		sign = "-"
	}
	return sign + groupThousands(intPart) + frac
}

// visibleLen returns the visible (terminal-cell) length of s, ignoring
// ANSI CSI escape sequences (\x1b[...m). Box-drawing and currency-
// symbol runes are counted as one cell each, matching how terminals
// render them. Use this in lieu of len() when computing widths for
// strings that may have been color-wrapped.
func visibleLen(s string) int {
	n := 0
	in := false
	for _, r := range s {
		if in {
			if r == 'm' {
				in = false
			}
			continue
		}
		if r == '\x1b' {
			in = true
			continue
		}
		n++
	}
	return n
}

func truncateVisible(s string, width int) string {
	if visibleLen(s) <= width {
		return s
	}
	if width <= 1 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= width {
		return s
	}
	return string(runes[:width-1]) + "."
}

// padRightVisible pads s on the right with spaces until its visible
// length is w, preserving any embedded ANSI escapes. No-op when s is
// already at or beyond width.
func padRightVisible(s string, w int) string {
	if d := w - visibleLen(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

// padLeftVisible is padRightVisible's right-aligning counterpart.
func padLeftVisible(s string, w int) string {
	if d := w - visibleLen(s); d > 0 {
		return strings.Repeat(" ", d) + s
	}
	return s
}

// padDash returns a right-aligned em-dash placeholder of visible width w.
// Em-dash is one terminal column despite being three UTF-8 bytes, so we
// can't rely on Printf's %Ns width verb (it counts bytes). Used for empty
// numeric cells so columns stay aligned whether or not data is present.
func padDash(w int) string {
	if w <= 1 {
		return "—"
	}
	return strings.Repeat(" ", w-1) + "—"
}
