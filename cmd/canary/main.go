// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
	_ "time/tzdata" // Standalone binaries must work without system timezone packages.

	"github.com/osauer/canary/v5/internal/agentguard"
	"github.com/osauer/canary/v5/internal/cli"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/rpc"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"

	// String vars so integration tests can shrink CLI wall-clock budgets with
	// `go build -ldflags -X ...` while production builds keep the defaults.
	cliUnaryTimeout     = "60s"
	cliLongUnaryTimeout = "90s"
)

func main() {
	args := os.Args[1:]
	if err := retiredProductEnvError(os.LookupEnv); err != nil {
		os.Exit(cli.ReportFailure(os.Stderr, "", args, cli.CodeUsage, err))
	}
	runtimeVersion := effectiveVersion()
	if len(args) == 0 {
		cli.PrintUsage(os.Stdout)
		return
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		cli.PrintUsage(os.Stdout)
		return
	}

	cmd := args[0]
	rest := args[1:]

	if cmd == "version" || cmd == "--version" {
		printVersion(os.Stdout, productidentity.Executable, hasJSONFlag(rest))
		return
	}

	if cmd == "internal-hook" {
		os.Exit(agentguard.RunCLI(rest, os.Stdin, os.Stderr))
	}

	// `canary daemon` is the long-lived background mode. Special-cased
	// before the autospawn path so that running it manually does the
	// right thing (start the daemon) instead of trying to dial its own
	// socket. The autospawn path also calls back into this entrypoint
	// with the same arg, via os.Executable() — single-binary discovery.
	if cmd == "daemon" {
		runDaemon(rest)
		return
	}

	// `canary mcp` runs the stdio MCP server, spoken by Claude Desktop and
	// other local MCP clients. Like `daemon`, special-cased before
	// autospawn — the MCP server itself dials (and autospawns if needed)
	// the daemon socket internally so it stays responsive across tool
	// calls.
	if cmd == "mcp" {
		os.Exit(runMCP(rest))
	}

	// `canary app` runs the mobile/PWA application layer. It owns its own
	// HyperServe HTTP lifecycle and dials the daemon internally, so it must
	// not go through the one-shot CLI autospawn path.
	if cmd == "app" {
		os.Exit(runApp(rest))
	}

	// `canary setup [client]` writes the MCP server entry into local AI
	// client config files (e.g. claude_desktop_config.json). Purely local
	// — no daemon involvement, special-cased here so we skip the dial.
	if cmd == "setup" {
		os.Exit(runSetup(rest))
	}

	// `canary update` self-updates the binary from GitHub releases.
	// Purely local — no daemon dial (the daemon may itself be the
	// binary we are about to replace; dialing into it before the
	// install would either spawn an idle one or skew the version
	// check). At the end of the install the CLI may restart the app
	// and then the daemon, on --restart or when the user agrees at the
	// prompt.
	if cmd == "update" {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		os.Exit(cli.RunUpdate(ctx, rest, runtimeVersion, os.Stdin, os.Stdout, os.Stderr))
	}

	// `canary restart` is local process management for the background daemon.
	// It must run before the normal autospawn path; otherwise a missing
	// daemon would be spawned first and then immediately restarted.
	if cmd == "restart" {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		os.Exit(cli.RunRestart(ctx, rest, os.Stdout, os.Stderr))
	}

	// `canary stop` is the same local process management, and must clear the
	// autospawn path for a sharper reason: dialling first would start the
	// daemon this command exists to stop.
	if cmd == "stop" {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		os.Exit(cli.RunStop(ctx, rest, os.Stdin, os.Stdout, os.Stderr))
	}

	color := cli.ShouldColor(os.Stdout)

	// `canary policy default|ensure|check --offline` work on local files only. ensure runs
	// from the installer before any daemon exists, so neither may autospawn.
	if cmd == "policy" && cli.PolicyLocalSubcommand(rest) {
		env := &cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Color: color, Version: runtimeVersion}
		os.Exit(cli.RunPolicyLocal(context.Background(), env, rest))
	}

	// `canary <cmd> --help` and `canary policy help ACTION` should not spawn
	// the daemon — render help and exit.
	if cli.HelpInvocation(cmd, rest) {
		env := &cli.Env{HelpOnly: true, Stdout: os.Stdout, Stderr: os.Stderr, Color: color}
		os.Exit(cli.Run(context.Background(), env, cmd, rest))
	}

	// Reject unknown subcommands before autospawn — sparing a dormant
	// install a 100ms+ daemon startup just to fail with the same
	// "unknown subcommand" message cli.Run would produce.
	if !cli.IsKnown(cmd) {
		env := &cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Color: color}
		os.Exit(cli.Run(context.Background(), env, cmd, rest))
	}

	// `canary feedback` must answer without a daemon and must never start
	// one: it dials the socket as it stands and otherwise reports that no
	// daemon was reachable.
	if cmd == "feedback" {
		os.Exit(runFeedback(rest, runtimeVersion, color))
	}

	socketPath := dial.DefaultSocketPath()
	conn, err := dial.Connect(socketPath)
	if errors.Is(err, dial.ErrSocketMissing) {
		conn, err = dial.AutospawnAndConnect(socketPath)
	}
	if err != nil {
		os.Exit(cli.ReportFailure(os.Stderr, cmd, rest, cli.CodeDaemonUnavailable, err))
	}
	defer conn.Close()

	// `status` already prints daemon_version in its body, so the extra
	// pre-flight check would just be noise there. Every other command
	// gets a version-skew check — a fast status.health round-trip whose
	// only output is a stderr warning if the daemon was built from a
	// different revision than this CLI binary.
	if cmd != "status" {
		if msg := daemonVersionMismatch(socketPath, runtimeVersion); msg != "" {
			cli.ReportWarning(os.Stderr, cmd, rest, msg)
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Apply a default per-invocation deadline so a non-responsive daemon
	// (deadlocked, SIGSTOP'd, kernel-stuck) cannot hang the CLI forever.
	// Streaming commands (account, positions and market with --watch)
	// bypass — a long-lived watch must outlive any unary budget.
	if !isStreamingInvocation(cmd, rest) {
		budget := unaryInvocationBudget(cmd, rest)
		var dlCancel context.CancelFunc
		ctx, dlCancel = context.WithTimeout(ctx, budget)
		defer dlCancel()
	}

	env := &cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: os.Stdin, Conn: conn, Version: runtimeVersion, Color: color, Origin: cli.DetectWriteOrigin(os.Stdin)}
	os.Exit(cli.Run(ctx, env, cmd, rest))
}

var retiredProductEnv = []struct {
	retired   string
	canonical string
}{
	{"IBKR_CONFIG", "CANARY_CONFIG"},
	{"IBKR_INSTALL_DIR", "CANARY_INSTALL_DIR"},
	{"IBKR_SOCKET", "CANARY_SOCKET"},
	{"IBKR_LOG", "CANARY_LOG"},
	{"IBKR_COLOR", "CANARY_COLOR"},
	{"IBKR_APP_ADDR", "CANARY_APP_ADDR"},
	{"IBKR_APP_PUBLIC_URL", "CANARY_APP_PUBLIC_URL"},
	{"IBKR_APP_REMOTE", "CANARY_APP_REMOTE"},
	{"IBKR_APP_REMOTE_URL", "CANARY_APP_REMOTE_URL"},
	{"IBKR_APP_STATE_DIR", "CANARY_APP_STATE_DIR"},
	{"IBKR_SPX_MEMBERS_AUTO_REFRESH", "CANARY_SPX_MEMBERS_AUTO_REFRESH"},
}

func retiredProductEnvError(lookup func(string) (string, bool)) error {
	for _, env := range retiredProductEnv {
		if _, exists := lookup(env.retired); exists {
			return fmt.Errorf("retired environment variable %s is set; use %s", env.retired, env.canonical)
		}
	}
	return nil
}

func unaryInvocationBudget(cmd string, rest []string) time.Duration {
	// Integration builds deliberately override these strings with tiny values
	// to exercise cancellation paths. Preserve that test seam exactly; normal
	// production defaults derive from the shared RPC timing catalog below.
	longClass := cmd == "technical" || cmd == "brief" || cmd == "stress"
	if cliUnaryTimeout != "60s" || cliLongUnaryTimeout != "90s" {
		if longClass {
			return parseDurationOr(cliLongUnaryTimeout, 90*time.Second)
		}
		return parseDurationOr(cliUnaryTimeout, 60*time.Second)
	}

	methods, headroom, floor := cliInvocationTiming(cmd, rest)
	return cliMethodBudget(methods, headroom, floor)
}

// cliInvocationTiming declares the RPC methods a one-shot command may call
// and the extra time its adapter needs for composed reads and rendering. The
// daemon budget itself stays in internal/rpc. A command may list more than one
// method when it composes several daemon reads under one invocation context.
func cliInvocationTiming(cmd string, rest []string) ([]string, time.Duration, time.Duration) {
	const ordinaryFloor = 60 * time.Second
	const longFloor = 90 * time.Second
	const ordinaryHeadroom = 5 * time.Second

	switch cmd {
	case "status":
		return []string{rpc.MethodStatusHealth, rpc.MethodAlertCandidates}, ordinaryHeadroom, ordinaryFloor
	case "profile":
		return []string{rpc.MethodProfileTake}, ordinaryHeadroom, ordinaryFloor
	case "account":
		return []string{rpc.MethodAccountSummary}, ordinaryHeadroom, ordinaryFloor
	case "positions":
		return []string{rpc.MethodPositionsList, rpc.MethodPositionsRisk}, ordinaryHeadroom, ordinaryFloor
	case "technical":
		return []string{rpc.MethodTechnical}, 15 * time.Second, longFloor
	case "locks":
		return []string{rpc.MethodHoldingLocksList, rpc.MethodHoldingLocksReplace}, ordinaryHeadroom, ordinaryFloor
	case "watchlist":
		return []string{rpc.MethodWatchlistList, rpc.MethodWatchlistReplace, rpc.MethodWatchlistAdd, rpc.MethodWatchlistRemove}, ordinaryHeadroom, ordinaryFloor
	case "setups":
		return []string{rpc.MethodSetupsEvaluate, rpc.MethodSetupsOptions, rpc.MethodSetupsCoverage, rpc.MethodSetupsMarkouts}, 15 * time.Second, longFloor
	case "chains":
		return []string{rpc.MethodChainsRecorded, rpc.MethodChainsRecordedRows}, ordinaryHeadroom, ordinaryFloor
	case "edge":
		if hasInvocationToken(rest, "replay") {
			return []string{rpc.MethodEdgeReplay}, ordinaryHeadroom, ordinaryFloor
		}
		return []string{rpc.MethodEdgeSnapshot}, ordinaryHeadroom, ordinaryFloor
	case "regime":
		return []string{rpc.MethodRegimeSnapshot}, ordinaryHeadroom, ordinaryFloor
	case "stress":
		return []string{rpc.MethodStressSnapshot}, ordinaryHeadroom, ordinaryFloor
	case "scorecard":
		return []string{rpc.MethodScorecardRead}, ordinaryHeadroom, ordinaryFloor
	case "brief":
		return []string{rpc.MethodBriefSnapshot}, 15 * time.Second, longFloor
	case "rules":
		return []string{rpc.MethodRulesSnapshot, rpc.MethodRulesHistory}, ordinaryHeadroom, ordinaryFloor
	case "policy":
		if hasInvocationToken(rest, "check") {
			return []string{rpc.MethodAccountSummary, rpc.MethodPositionsList, rpc.MethodSettingsGet, rpc.MethodRiskPolicySnapshot}, ordinaryHeadroom, ordinaryFloor
		}
		return []string{rpc.MethodRiskPolicySnapshot, rpc.MethodRiskPolicyCapitalEvent, rpc.MethodRiskPolicyOverride, rpc.MethodRiskPolicyResetDrawdown, rpc.MethodRiskPolicyCorrectPeak}, ordinaryHeadroom, ordinaryFloor
	case "recon":
		return []string{rpc.MethodReconSnapshot, rpc.MethodReconStatus, rpc.MethodReconCheck, rpc.MethodReconBacktest, rpc.MethodReconDismiss, rpc.MethodReconEquity}, ordinaryHeadroom, ordinaryFloor
	case "reporting":
		return []string{rpc.MethodReportingStatus}, ordinaryHeadroom, ordinaryFloor
	case "proposals":
		// A repayment's prepare and send run up to 150 s in the daemon, and the
		// daemon keeps going when the CLI gives up: the CLI waits longer, so its
		// caller never reads a send still running as finished.
		if hasInvocationToken(rest, "prepare-bundle", "submit-bundle", "bundle-status") {
			return []string{rpc.MethodTradeProposalsPrepareBundle, rpc.MethodTradeProposalsSubmitBundle, rpc.MethodTradeProposalsPreparedBundleStatus}, ordinaryHeadroom, ordinaryFloor
		}
		if hasInvocationToken(rest, "reduce") && hasInvocationToken(rest, "--portfolio", "-portfolio") {
			return []string{rpc.MethodTradeProposalsReducePortfolioPreview, rpc.MethodTradeProposalsReducePortfolioSubmit}, 30 * time.Second, ordinaryFloor
		}
		return []string{rpc.MethodAutoTradeStatus, rpc.MethodTradeProposalsSnapshot, rpc.MethodTradeProposalsRefresh, rpc.MethodTradeProposalsPreview, rpc.MethodTradeProposalsSubmit, rpc.MethodTradeProposalsIgnore, rpc.MethodTradeProposalsRequestStop, rpc.MethodTradeProposalsReducePreview, rpc.MethodTradeProposalsReduceSubmit}, ordinaryHeadroom, ordinaryFloor
	case "opportunities":
		return []string{rpc.MethodOpportunitiesStatus, rpc.MethodOpportunitiesSnapshot, rpc.MethodOpportunitiesRefresh, rpc.MethodOpportunitiesPreviewExercise, rpc.MethodOpportunitiesSubmitExercise, rpc.MethodOpportunitiesIgnore}, ordinaryHeadroom, ordinaryFloor
	case "trading":
		return []string{rpc.MethodTradingStatus}, ordinaryHeadroom, ordinaryFloor
	case "settings":
		return []string{rpc.MethodSettingsGet, rpc.MethodSettingsUpdate}, ordinaryHeadroom, ordinaryFloor
	case "orders":
		return []string{rpc.MethodOrdersOpen, rpc.MethodOrdersHistory}, ordinaryHeadroom, ordinaryFloor
	case "order":
		if hasInvocationToken(rest, "cancel") {
			return []string{rpc.MethodOrderCancel}, ordinaryHeadroom, ordinaryFloor
		}
		if hasInvocationToken(rest, "tws-cancel") {
			return []string{rpc.MethodOrdersOpen, rpc.MethodOrderTWSCancel}, ordinaryHeadroom, ordinaryFloor
		}
		if hasInvocationToken(rest, "tws-modify") {
			return []string{rpc.MethodOrdersOpen, rpc.MethodOrderTWSModify}, ordinaryHeadroom, ordinaryFloor
		}
		return []string{rpc.MethodOrderStatus}, ordinaryHeadroom, ordinaryFloor
	default:
		return nil, ordinaryHeadroom, ordinaryFloor
	}
}

func cliMethodBudget(methods []string, headroom, floor time.Duration) time.Duration {
	budget := floor
	for _, method := range methods {
		timing, ok := rpc.LookupMethodTiming(method)
		if !ok {
			continue
		}
		if candidate := timing.ClientTimeout(headroom); candidate > budget {
			budget = candidate
		}
	}
	return budget
}

func hasInvocationToken(args []string, tokens ...string) bool {
	for _, arg := range args {
		if slices.Contains(tokens, arg) {
			return true
		}
	}
	return false
}

func parseDurationOr(raw string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

// daemonVersionMismatch returns the warning for a daemon built from another
// version than this CLI, or "". It uses a separate connection so a response
// that arrives after its timeout cannot be mistaken for the user's command
// result.
func daemonVersionMismatch(socketPath, cliVersion string) string {
	if cliVersion == "" || cliVersion == "dev" {
		return ""
	}
	conn, err := dial.Connect(socketPath)
	if err != nil {
		return ""
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	daemonVersion, err := conn.DaemonVersion(ctx)
	if err != nil || daemonVersion == "" || daemonVersion == "dev" || daemonVersion == cliVersion {
		return ""
	}
	return fmt.Sprintf("CLI version %s does not match daemon version %s — run `%s restart` to pick up the new binary.",
		cliVersion, daemonVersion, productidentity.Executable)
}

// isStreamingInvocation reports whether the CLI invocation will hold the
// daemon socket open for an open-ended account or position watch.
func isStreamingInvocation(cmd string, args []string) bool {
	switch cmd {
	case "account", "positions", "market":
	default:
		return false
	}
	for _, a := range args {
		if a == "--watch" || a == "-watch" || a == "--watch=true" {
			return true
		}
	}
	return false
}

// runFeedback runs `canary feedback` against the daemon if one answers on
// the socket, with a bounded read budget, and without one otherwise.
func runFeedback(rest []string, runtimeVersion string, color bool) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx, dlCancel := context.WithTimeout(ctx, unaryInvocationBudget("feedback", rest))
	defer dlCancel()
	env := &cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Version: runtimeVersion, Color: color}
	if conn, err := dial.Connect(dial.DefaultSocketPath()); err == nil {
		defer conn.Close()
		env.Conn = conn
	}
	return cli.Run(ctx, env, "feedback", rest)
}
