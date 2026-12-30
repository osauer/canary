// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func runProposals(ctx context.Context, env *Env, args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	subIdx := proposalsSubcommandIndex(args)
	if subIdx < 0 {
		if len(args) == 1 && helpArg(args[0]) {
			return printCommandUsage(env, "proposals")
		}
		subIdx = 0
	}
	sub := args[subIdx]
	args = append(append([]string{}, args[:subIdx]...), args[subIdx+1:]...)
	switch sub {
	case "status":
		return runProposalsStatus(ctx, env, args)
	case "refresh":
		return runProposalsRefresh(ctx, env, args)
	case "list":
		return runProposalsList(ctx, env, args)
	case "preview":
		return runProposalsPreview(ctx, env, args)
	case "prepare":
		return runProposalsPrepare(ctx, env, args)
	case "prepared-status":
		return runProposalsPreparedStatus(ctx, env, args)
	case "prepare-bundle":
		return runProposalsPrepareBundle(ctx, env, args)
	case "submit-bundle":
		return runProposalsSubmitBundle(ctx, env, args)
	case "bundle-status":
		return runProposalsBundleStatus(ctx, env, args)
	case "submit":
		return runProposalsSubmit(ctx, env, args)
	case "reduce":
		return runProposalsReduce(ctx, env, args)
	case "request-stop":
		return runProposalsRequestStop(ctx, env, args)
	case "ignore":
		return runProposalsIgnore(ctx, env, args)
	case "veto":
		return runProposalsVeto(ctx, env, args)
	case "queue":
		return runProposalsQueue(ctx, env, args)
	default:
		return fail(env, "proposals: unknown subcommand %q", sub)
	}
}

func proposalsSubcommandIndex(args []string) int {
	for i, arg := range args {
		switch arg {
		case "status", "refresh", "list", "preview", "prepare", "prepared-status", "prepare-bundle", "submit-bundle", "bundle-status", "submit", "reduce", "request-stop", "ignore", "veto", "queue":
			return i
		}
	}
	return -1
}

func runProposalsStatus(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals status")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	var res rpc.AutoTradeStatus
	if err := rpc.Call(ctx, env.Conn, api.AutoTradeStatus, rpc.NoParams{}, &res); err != nil {
		return fail(env, "proposals status: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderProposalStatusText(env, &res)
	return 0
}

func runProposalsRefresh(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals refresh")
	details := fs.Bool("details", false, "include full proposal evidence and diagnostics")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	var res rpc.TradeProposalSnapshot
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsRefresh, rpc.TradeProposalRefreshParams{Show: true}, &res); err != nil {
		return fail(env, "proposals refresh: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	if *details {
		renderProposalsDetailsDisplay(env, &res)
	} else {
		renderProposalsSummary(env, &res)
	}
	return 0
}

func runProposalsList(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals list")
	details := fs.Bool("details", false, "include full proposal evidence and diagnostics")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	var res rpc.TradeProposalSnapshot
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsSnapshot, rpc.TradeProposalSnapshotParams{Show: true}, &res); err != nil {
		return fail(env, "proposals list: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	if *details {
		renderProposalsDetailsDisplay(env, &res)
	} else {
		renderProposalsSummary(env, &res)
	}
	return 0
}

func runProposalsPreview(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals preview")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	qty := fs.Int("quantity", 0, "selected quantity; defaults to proposal quantity")
	timeout := fs.Duration("timeout", 5*time.Second, "quote/WhatIf timeout")
	fastPath := fs.Bool("fast-path", false, "use current snapshot for supported fast previews such as trailing stops")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 2 {
		return fail(env, "proposals preview: usage is `canary proposals preview KEY REVISION`")
	}
	var res rpc.TradeProposalPreviewResult
	params := rpc.TradeProposalPreviewParams{Key: fs.Arg(0), Revision: fs.Arg(1), Quantity: *qty, TimeoutMs: int(timeout.Milliseconds()), FastPath: *fastPath}
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsPreview, params, &res); err != nil {
		return fail(env, "proposals preview: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderProposalPreviewText(env, &res)
	return 0
}

func runProposalsSubmit(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals submit")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	preparedStdin := fs.Bool("prepared-ref-stdin", false, "read the private prepared proposal reference from standard input")
	qty := fs.Int("quantity", 0, "selected quantity; defaults to proposal quantity")
	fastPath := fs.Bool("fast-path", true, "perform one-confirm preview+submit")
	timeout := fs.Duration("timeout", 5*time.Second, "quote/WhatIf timeout")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 2 {
		return fail(env, "proposals submit: usage is `canary proposals submit KEY REVISION`")
	}
	var reference string
	if *preparedStdin {
		if *qty != 0 {
			return fail(env, "prepared proposal submit does not accept a quantity override")
		}
		var err error
		reference, err = readPreparedProposalReference(env)
		if err != nil {
			return fail(env, "%v", err)
		}
	}
	var res rpc.TradeProposalSubmitResult
	params := rpc.TradeProposalSubmitParams{PreparedRef: reference, Key: fs.Arg(0), Revision: fs.Arg(1), Quantity: *qty, FastPath: *fastPath, TimeoutMs: int(timeout.Milliseconds()), Origin: env.Origin}
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsSubmit, params, &res); err != nil {
		return fail(env, "proposals submit: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderProposalSubmitText(env, &res)
	return 0
}

// runProposalsReduce is a discretionary partial close of a held position by a
// chosen percentage. It previews by default and only places with --submit, so a
// bare invocation is always safe to run. The holding is identified by --con-id
// (preferred; required for option legs) or a unique stock SYMBOL.
//
// --portfolio trims net delta-adjusted portfolio risk by the chosen
// percentage: percent is the share of NET portfolio delta to remove, not a
// flat per-position cut. Hedges (positions whose delta is opposite-signed to
// net exposure) are never selected — there is no opt-out, because trimming
// one would increase net risk rather than reduce it. --include-hedges only
// applies to the single-holding path, so it is a hard error alongside
// --portfolio rather than a silent no-op.
//
// A preview returns a signed token per order with the exact terms it binds.
// `--submit --preview-token TOKEN` places exactly those terms (one token per
// leg with --portfolio); the daemon refuses, and sends nothing, when the token
// is stale, the position shrank below the reviewed quantity, the mid left the
// reviewed bound, or any gate refuses. `--submit` without a token previews at
// the live book and places that: the human path, where no one reviewed exact
// terms beforehand.
func runProposalsReduce(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals reduce")
	f := registerProposalsReduceFlags(fs.FlagSet)
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	f.args = fs.Args()
	f.set = map[string]bool{}
	fs.Visit(func(used *flag.Flag) { f.set[used.Name] = true })
	if refusal := f.refusal(); refusal != "" {
		return fail(env, "proposals reduce: %s", refusal)
	}
	if f.portfolio {
		return runProposalsReducePortfolio(ctx, env, f)
	}
	return runProposalsReduceHolding(ctx, env, f)
}

// proposalsReduceFlags is one `canary proposals reduce` command line: the
// flags' values, the positional arguments, and which flags were written.
type proposalsReduceFlags struct {
	json, includeHedges, portfolio, submit, plan bool
	percent, conID                               int
	adaptive, requestRef, mode                   string
	tokens, sectors, proposalKeys                []string
	minBeta                                      float64
	timeout                                      time.Duration
	args                                         []string
	set                                          map[string]bool
}

func registerProposalsReduceFlags(fs *flag.FlagSet) *proposalsReduceFlags {
	f := &proposalsReduceFlags{}
	repeated := func(values *[]string) func(string) error {
		return func(v string) error {
			if v = strings.TrimSpace(v); v != "" {
				*values = append(*values, v)
			}
			return nil
		}
	}
	fs.BoolVar(&f.json, "json", false, "emit machine-readable JSON")
	fs.IntVar(&f.percent, "percent", 0, "percentage to reduce: 25, 50, 75, or 100 (in --portfolio mode: share of net portfolio delta to remove, not a flat per-position cut)")
	fs.IntVar(&f.conID, "con-id", 0, "contract ID of the holding (preferred; required for option legs)")
	fs.BoolVar(&f.includeHedges, "include-hedges", false, "allow trimming a protective short (hedge) such as long index puts")
	fs.BoolVar(&f.portfolio, "portfolio", false, "trim net portfolio delta-adjusted risk (risk-off sweep) instead of one holding")
	fs.BoolVar(&f.submit, "submit", false, "place the order; without this flag the command only previews")
	fs.StringVar(&f.adaptive, "adaptive-priority", "", "IBKR Adaptive priority on the limit: Normal (the default where the contract supports it), Patient, Urgent, or none for a plain limit")
	fs.StringVar(&f.requestRef, "request-ref", "", "name this submission; a retry with the same reference replays its result and never sends twice")
	fs.Func("preview-token", "with --submit, place exactly the reviewed terms of this token from a reduce preview (repeat once per leg with --portfolio)", repeated(&f.tokens))
	fs.StringVar(&f.mode, "mode", "", "with --portfolio: net (trim the net delta of the book with locked core holdings counted, the default), longs (the same share of every long), all (every unlocked line, shorts bought back), or hedge (sell Micro S&P futures until a 10% fall leaves the book about even; a preview mints the leg's token, submitted with --submit --preview-token)")
	fs.Func("sector", "with --mode longs|all: only lines in this GICS sector (repeatable)", repeated(&f.sectors))
	fs.Float64Var(&f.minBeta, "min-beta", 0, "with --mode longs|all: only lines whose beta to the index is at least this")
	fs.BoolVar(&f.plan, "plan", false, "with --portfolio: size the legs and score them without broker previews (index fall and rise, loss measure against the loss room, half-spread trading cost); nothing can be submitted from a plan")
	fs.Func("proposal", "with --portfolio --plan: price this proposal (its key) instead of a sweep (repeatable); the plan is the book with every named proposal filled", repeated(&f.proposalKeys))
	fs.DurationVar(&f.timeout, "timeout", 5*time.Second, "quote/WhatIf timeout")
	return f
}

// written reports whether any of the named flags is on the command line, even
// with its default value.
func (f *proposalsReduceFlags) written(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return f.set[name] })
}

// refusal says why the flags cannot be combined, or "" when the command line
// states one request.
func (f *proposalsReduceFlags) refusal() string {
	if f.adaptive != "" && !slices.Contains([]string{"normal", "patient", "urgent", "none"}, strings.ToLower(f.adaptive)) {
		return "--adaptive-priority must be Normal, Patient, Urgent or none"
	}
	if !f.submit && (len(f.tokens) > 0 || f.written("request-ref")) {
		return "--preview-token and --request-ref go with --submit; a preview mints the token"
	}
	if refusal := f.sizeRefusal(); refusal != "" {
		return refusal
	}
	if !f.portfolio && f.written("mode", "sector", "min-beta", "plan") {
		return "--mode, --sector, --min-beta and --plan go with --portfolio"
	}
	return ""
}

// sizeRefusal checks that exactly one thing states the size: a reviewed
// token, the named proposals and the index hedge each carry their own, and
// everything else needs --percent.
func (f *proposalsReduceFlags) sizeRefusal() string {
	switch {
	case len(f.tokens) > 0:
		if len(f.args) > 0 || f.written("percent", "con-id", "include-hedges", "adaptive-priority") {
			return "the token carries the holding, size and algorithm; drop SYMBOL, --percent, --con-id, --include-hedges and --adaptive-priority"
		}
		if !f.portfolio && len(f.tokens) > 1 {
			return "one holding takes one --preview-token; --portfolio takes one per leg"
		}
	case len(f.proposalKeys) > 0:
		if !f.portfolio || !f.plan || f.submit || f.written("percent", "mode", "sector", "min-beta") || len(f.args) > 0 || f.conID > 0 {
			return "--proposal goes with --portfolio --plan alone; the proposals carry their own size"
		}
	case strings.EqualFold(strings.TrimSpace(f.mode), rpc.ReduceModeHedge):
		if !f.portfolio || f.submit || f.written("percent", "sector", "min-beta", "adaptive-priority") || len(f.args) > 0 || f.conID > 0 {
			return "--mode hedge goes with --portfolio alone (and --plan to price it only); the hedge is sized to neutral, and its preview's token is placed with --portfolio --submit --preview-token TOKEN"
		}
	case f.percent <= 0 || f.percent > 100:
		return "--percent must be between 1 and 100 (the app offers 25/50/75/100)"
	}
	return ""
}

// runProposalsReducePortfolio previews, plans or submits a reduction of the
// whole book. A submit alone carries the origin, the reviewed tokens and the
// request reference.
func runProposalsReducePortfolio(ctx context.Context, env *Env, f *proposalsReduceFlags) int {
	if f.written("include-hedges") {
		return fail(env, "proposals reduce --portfolio never selects a locked holding (canary locks) and, in net mode, nothing opposite the net direction; --include-hedges has no effect here, drop it")
	}
	if len(f.args) > 0 || f.conID > 0 {
		return fail(env, "proposals reduce --portfolio sweeps the whole book; do not pass SYMBOL or --con-id")
	}
	if f.plan && f.submit {
		return fail(env, "proposals reduce: --plan only sizes the sweep; drop --submit")
	}
	params := rpc.TradeProposalReducePortfolioParams{Percent: f.percent, AdaptivePriority: f.adaptive, TimeoutMs: int(f.timeout.Milliseconds()),
		Mode: strings.ToLower(strings.TrimSpace(f.mode)), Sectors: f.sectors, MinBeta: f.minBeta, PlanOnly: f.plan, ProposalKeys: f.proposalKeys}
	method := api.TradeProposalsReducePortfolioPreview
	if f.submit {
		method = api.TradeProposalsReducePortfolioSubmit
		params.Origin = env.Origin
		params.PreviewTokens = f.tokens
		params.RequestRef = strings.TrimSpace(f.requestRef)
	}
	var res rpc.TradeProposalReducePortfolioResult
	if err := rpc.Call(ctx, env.Conn, method, params, &res); err != nil {
		return fail(env, "proposals reduce: %v", err)
	}
	if f.json {
		return printJSON(env, res)
	}
	renderProposalReducePortfolioText(env, &res, f.submit)
	return 0
}

// runProposalsReduceHolding previews or submits a reduction of one holding,
// named by symbol, contract id or the reviewed token.
func runProposalsReduceHolding(ctx context.Context, env *Env, f *proposalsReduceFlags) int {
	symbol := ""
	switch len(f.args) {
	case 0:
	case 1:
		symbol = strings.TrimSpace(f.args[0])
	default:
		return fail(env, "proposals reduce: usage is `canary proposals reduce [SYMBOL] --percent N [--con-id ID] [--include-hedges] [--adaptive-priority P] [--submit [--preview-token TOKEN] [--request-ref REF]]`")
	}
	if f.conID <= 0 && symbol == "" && len(f.tokens) == 0 {
		return fail(env, "proposals reduce: provide a SYMBOL or --con-id (or --portfolio for the whole book)")
	}
	params := rpc.TradeProposalReduceParams{
		ConID:            f.conID,
		Symbol:           symbol,
		Percent:          f.percent,
		IncludeHedges:    f.includeHedges,
		AdaptivePriority: f.adaptive,
		TimeoutMs:        int(f.timeout.Milliseconds()),
	}
	method := api.TradeProposalsReducePreview
	if f.submit {
		method = api.TradeProposalsReduceSubmit
		params.Origin = env.Origin
		params.RequestRef = strings.TrimSpace(f.requestRef)
		if len(f.tokens) == 1 {
			params.PreviewToken = f.tokens[0]
		}
	}
	var res rpc.TradeProposalReduceResult
	if err := rpc.Call(ctx, env.Conn, method, params, &res); err != nil {
		return fail(env, "proposals reduce: %v", err)
	}
	if f.json {
		return printJSON(env, res)
	}
	renderProposalReduceText(env, &res, f.submit)
	return 0
}

// runProposalsRequestStop asks the daemon to generate a protective
// trailing-stop proposal for one named stock/ETF holding now. Generation
// only: it never places an order. The printed KEY/REVISION feed the ordinary
// `canary proposals preview` and `canary proposals submit` gates.
func runProposalsRequestStop(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals request-stop")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	conID := fs.Int("con-id", 0, "contract ID of the holding (preferred when a symbol is ambiguous)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	symbol := ""
	switch fs.NArg() {
	case 0:
	case 1:
		symbol = strings.TrimSpace(fs.Arg(0))
	default:
		return fail(env, "proposals request-stop: usage is `canary proposals request-stop [SYMBOL] [--con-id ID]`")
	}
	if *conID <= 0 && symbol == "" {
		return fail(env, "proposals request-stop: provide a SYMBOL or --con-id")
	}
	params := rpc.TradeProposalRequestStopParams{ConID: *conID, Symbol: symbol, Show: true}
	var res rpc.TradeProposalRequestStopResult
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsRequestStop, params, &res); err != nil {
		return fail(env, "proposals request-stop: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderProposalRequestStopText(env, &res)
	return 0
}

func renderProposalRequestStopText(env *Env, res *rpc.TradeProposalRequestStopResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Request Stop  accepted=%v\n", res.Accepted)
	holding := res.Symbol
	if res.ConID > 0 {
		holding = fmt.Sprintf("%s (conID %d)", res.Symbol, res.ConID)
	}
	statusRow(env, out, "Holding", strings.TrimSpace(holding))
	if res.ProposalKey != "" {
		statusRow(env, out, "Proposal", res.ProposalKey)
		statusRow(env, out, "Revision", res.Revision)
	}
	if res.IgnoreCleared {
		statusRow(env, out, "Ignore", "prior advisory ignore cleared by this request")
	}
	if p := res.Proposal; p != nil {
		head := fmt.Sprintf("%s %d %s", p.Action, p.Quantity, p.Symbol)
		if p.OrderType != "" {
			head += "  " + p.OrderType
		}
		if p.Trail != nil {
			head += " " + formatOrderTrail(p.Trail)
		}
		statusRow(env, out, "Order", head)
		if sizing := formatProposalTrailSizing(p.TrailSizing); sizing != "" {
			statusRow(env, out, "Trail sizing", sizing)
		}
		renderProposalRiskTicket(env, out, p)
	}
	if res.Message != "" {
		statusRow(env, out, "Message", res.Message)
	}
	if res.Accepted && res.ProposalKey != "" {
		statusRow(env, out, "Next", fmt.Sprintf("canary proposals preview %s %s", res.ProposalKey, res.Revision))
	}
	printTradingBlockers(out, "  ", res.Blockers)
	fmt.Fprintln(out)
}

func renderProposalReduceText(env *Env, res *rpc.TradeProposalReduceResult, submitted bool) {
	out := env.Stdout
	fmt.Fprintln(out)
	title := "Reduce Preview"
	if submitted {
		title = "Reduce Submit"
	}
	fmt.Fprintf(out, "%s  accepted=%v submit_eligible=%v\n", title, res.Accepted, res.SubmitEligible)
	holding := res.Symbol
	if res.ConID > 0 {
		holding = fmt.Sprintf("%s (conID %d)", res.Symbol, res.ConID)
	}
	statusRow(env, out, "Holding", strings.TrimSpace(holding))
	if res.ReduceQuantity > 0 {
		posQty := res.PositionQuantity
		if posQty < 0 {
			posQty = -posQty
		}
		statusRow(env, out, "Reduce", fmt.Sprintf("%s %d of %g %s (%d%%)", res.Action, res.ReduceQuantity, posQty, positionUnit(res.SecType), res.Percent))
	}
	if res.HedgeLike {
		statusRow(env, out, "Hedge", "holding is a protective short")
	}
	statusRow(env, out, "Token ID", res.PreviewTokenID)
	if res.PreviewToken != "" {
		literalStatusRow(env, out, "Token", res.PreviewToken)
	}
	renderReduceTerms(env, out, "", res.Terms)
	renderProposalOrderPreview(env, out, res.Preview)
	if submitted && res.Place != nil {
		statusRow(env, out, "Order ref", res.OrderRef)
		statusRow(env, out, "Broker ID", strconv.Itoa(res.Place.ReservedOrderID))
		statusRow(env, out, "Lifecycle", nonEmpty(res.Place.LifecycleStatus, res.Place.SendState))
		if res.Place.Status != "" {
			statusRow(env, out, "Status", res.Place.Status)
		}
		if res.Place.OCAGroup != "" {
			statusRow(env, out, "OCA group", fmt.Sprintf("%s (type %d)", res.Place.OCAGroup, res.Place.OCAType))
		}
	}
	if res.RequestRef != "" {
		statusRow(env, out, "Request ref", res.RequestRef)
	}
	if res.Replayed {
		statusRow(env, out, "Replayed", "true (idempotent retry; nothing placed)")
	}
	if res.Message != "" {
		statusRow(env, out, "Message", res.Message)
	}
	printTradingBlockers(out, "  ", res.Blockers)
	fmt.Fprintln(out)
}

// renderReduceTerms prints the exact terms a reduce token binds: the order
// as the broker will receive it, the algorithm, the worst price the submit
// holds the market to, and when the token expires.
func renderReduceTerms(env *Env, out io.Writer, indent string, terms *rpc.TradeProposalReduceTerms) {
	if terms == nil {
		return
	}
	statusRow(env, out, indent+"Terms", formatReduceTerms(terms))
	b := terms.PriceBound
	if b.WorstPrice > 0 {
		where, worse := "below", "lower"
		if b.Side == "ask" {
			where, worse = "above", "higher"
		}
		if b.AllowancePct == 0 {
			statusRow(env, out, indent+"Worst price", fmt.Sprintf("%s · the %s itself; not sent if the %s is %s", formatReducePrice(b.WorstPrice), b.Side, b.Side, worse))
		} else {
			statusRow(env, out, indent+"Worst price", fmt.Sprintf("%s · %.2f%% %s the %s %s; not sent if the %s is %s", formatReducePrice(b.WorstPrice), b.AllowancePct, where, b.Side, formatReducePrice(b.Reference), b.Side, worse))
		}
	}
	if !terms.ExpiresAt.IsZero() {
		statusRow(env, out, indent+"Expires", terms.ExpiresAt.Format(time.RFC3339))
	}
}

// formatReduceTerms is one line of the order as reviewed: side, quantity,
// contract, type, limit, time in force and algorithm.
func formatReduceTerms(terms *rpc.TradeProposalReduceTerms) string {
	if terms == nil {
		return ""
	}
	c := terms.Contract
	name := c.Symbol
	switch {
	case strings.EqualFold(c.SecType, "OPT"):
		name = fmt.Sprintf("%s %s %s%s", c.Symbol, c.Expiry, formatReducePrice(c.Strike), strings.ToUpper(c.Right))
	case strings.EqualFold(c.SecType, "FUT") && c.LocalSymbol != "":
		name = c.LocalSymbol
	}
	algo := "plain limit"
	switch {
	case terms.Algo != "":
		algo = fmt.Sprintf("%s %s", terms.Algo, terms.AdaptivePriority)
	case terms.AlgoNote != "":
		algo += " (" + terms.AlgoNote + ")"
	}
	return fmt.Sprintf("%s %d %s %s %s %s · %s", terms.Action, terms.Quantity, name, terms.OrderType, formatReducePrice(terms.LimitPrice), terms.TIF, algo)
}

// formatReducePrice prints a price with two decimals, or four only when the
// value has more than two.
func formatReducePrice(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if dot := strings.IndexByte(s, '.'); dot >= 0 && len(s)-dot-1 > 2 {
		return fmt.Sprintf("%.4f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

func renderProposalReducePortfolioText(env *Env, res *rpc.TradeProposalReducePortfolioResult, submitted bool) {
	out := env.Stdout
	fmt.Fprintln(out)
	title := "Portfolio Reduce Preview"
	if res.PlanOnly {
		title = "Portfolio Reduce Plan"
	}
	if submitted {
		title = "Portfolio Reduce Submit"
	}
	fmt.Fprintf(out, "%s  accepted=%v\n", title, res.Accepted)
	renderReducePortfolioSize(env, out, res)
	renderReducePortfolioScores(env, out, res)
	if len(res.Kept) > 0 {
		kept := make([]string, 0, len(res.Kept))
		for _, k := range res.Kept {
			kept = append(kept, k.Symbol+" ("+strings.ReplaceAll(k.Reason, "_", " ")+")")
		}
		statusRow(env, out, "Kept", strings.Join(kept, ", "))
	}
	verb := "eligible"
	if submitted {
		verb = "placed"
	}
	if res.PlanOnly {
		statusRow(env, out, "Legs", fmt.Sprintf("%d planned · %d blocked of %d", res.LegCount-res.BlockedCount, res.BlockedCount, res.LegCount))
	} else {
		statusRow(env, out, "Legs", fmt.Sprintf("%d %s · %d blocked of %d", res.EligibleCount, verb, res.BlockedCount, res.LegCount))
	}
	renderReducePortfolioDelta(env, out, res)
	if res.TotalNotional != 0 || res.FXIncomplete {
		total := formatProposalMoney(res.TotalNotional, res.BaseCurrency)
		if res.FXIncomplete {
			total += " [fx incomplete]"
		}
		statusRow(env, out, "Total notional", total)
	}
	if res.RequestRef != "" {
		statusRow(env, out, "Request ref", res.RequestRef)
	}
	if res.Replayed {
		statusRow(env, out, "Replayed", "true (idempotent retry; nothing placed)")
	}
	renderReducePortfolioUntouched(env, out, res.UntouchedPositions)
	printTradingBlockers(out, "  ", res.Blockers)
	for _, leg := range res.Legs {
		renderReducePortfolioLeg(env, out, leg, reduceLegState(leg, res.PlanOnly, submitted))
	}
	fmt.Fprintln(out)
}

// renderReducePortfolioSize says what sized the sweep: the named proposals, a
// share of the longs, of every line or of net delta, or the index hedge.
func renderReducePortfolioSize(env *Env, out io.Writer, res *rpc.TradeProposalReducePortfolioResult) {
	switch res.Mode {
	case rpc.ReduceModeProposals:
		statusRow(env, out, "Proposals", fmt.Sprintf("%d named, each at its own size", res.LegCount))
	case rpc.ReduceModeLongs:
		statusRow(env, out, "Percent", fmt.Sprintf("%d%% of every long", res.Percent))
	case rpc.ReduceModeAll:
		statusRow(env, out, "Percent", fmt.Sprintf("%d%% of every unlocked line", res.Percent))
	case rpc.ReduceModeHedge:
		statusRow(env, out, "Hedge", "Micro S&P futures until a 10% fall leaves the book about even")
		if res.RollDue {
			statusRow(env, out, "Roll due", res.RollDueMessage)
		}
		if res.HedgeNotNeeded {
			statusRow(env, out, "Not needed", res.HedgeNotNeededMessage)
		}
	default:
		statusRow(env, out, "Percent", fmt.Sprintf("%d%% of net delta", res.Percent))
	}
}

// renderReducePortfolioScores prints what the plan changes and costs: the
// book's result on an index fall and rise, the loss measure against its
// room, and the trading cost, each named unknown rather than shown as zero.
func renderReducePortfolioScores(env *Env, out io.Writer, res *rpc.TradeProposalReducePortfolioResult) {
	if label, value := formatIndexLoss(&res.IndexLoss, res.BaseCurrency); value != "" {
		statusRow(env, out, label, value)
	}
	if label, value := formatIndexRise(&res.IndexLoss, res.BaseCurrency); value != "" {
		statusRow(env, out, label, value)
	}
	switch m := res.PlanLossMeasure; {
	case m.LossMeasureBeforeBase != nil && m.LossMeasureAfterBase != nil && m.LossRoomBase != nil:
		statusRow(env, out, "Loss measure", formatProposalMoney(*m.LossMeasureBeforeBase, res.BaseCurrency)+" now, "+formatProposalMoney(*m.LossMeasureAfterBase, res.BaseCurrency)+
			" after, of "+formatProposalMoney(*m.LossRoomBase, res.BaseCurrency)+" room")
	case m.LossMeasureUnknown != "":
		statusRow(env, out, "Loss measure", "unknown: "+m.LossMeasureUnknown)
	}
	switch {
	case res.TradeCostBase != nil && *res.TradeCostBase == 0:
		statusRow(env, out, "Trading cost", "none")
	case res.TradeCostBase != nil:
		statusRow(env, out, "Trading cost", formatProposalMoney(*res.TradeCostBase, res.BaseCurrency)+", half the quoted spread")
	case res.TradeCostUnknown != "":
		statusRow(env, out, "Trading cost", "unknown: "+res.TradeCostUnknown)
	}
}

// renderReducePortfolioDelta prints the net delta before and after, how much
// of the target the legs reach, and whether positions are missing from it.
func renderReducePortfolioDelta(env *Env, out io.Writer, res *rpc.TradeProposalReducePortfolioResult) {
	if res.TargetDollarDelta != 0 || res.NetDollarDeltaAfter != nil {
		statusRow(env, out, "Delta scope", "the book without locked hedges; locked holdings are never traded")
	}
	if res.TargetDollarDelta != 0 {
		statusRow(env, out, "Net delta (before)", formatProposalMoney(res.NetDollarDeltaBefore, res.BaseCurrency))
		statusRow(env, out, "Target removed", formatProposalMoney(res.TargetDollarDelta, res.BaseCurrency))
		achieved := formatProposalMoney(res.AchievedDollarDelta, res.BaseCurrency)
		if res.AchievedPctOfTarget != nil {
			achieved += fmt.Sprintf(" (%.0f%% of target)", *res.AchievedPctOfTarget)
		}
		statusRow(env, out, "Achieved", achieved)
	}
	if res.NetDollarDeltaAfter != nil {
		after := fmt.Sprintf("%.2f", *res.NetDollarDeltaAfter)
		if strings.TrimSpace(res.BaseCurrency) != "" {
			after = formatMoneyCcyForPnL(*res.NetDollarDeltaAfter, res.BaseCurrency)
		}
		statusRow(env, out, "Net delta (after)", after+" (estimated after eligible preview legs fill)")
	}
	if res.NetDeltaIncomplete {
		statusRow(env, out, "Note", "net delta is a partial-book estimate; some positions had no computable delta")
	}
}

// renderReducePortfolioUntouched lists the positions the sweep leaves alone
// and why. A nil list means they were not reported and prints nothing.
func renderReducePortfolioUntouched(env *Env, out io.Writer, positions []rpc.TradeProposalReduceUntouchedPosition) {
	if positions == nil {
		return
	}
	untouched := fmt.Sprintf("%d %s", len(positions), plural(len(positions), "position", "positions"))
	if len(positions) == 0 {
		untouched = "none"
	}
	statusRow(env, out, "Untouched", untouched)
	for _, position := range positions {
		identity := queuedContractLabel(position.Contract)
		if position.Contract.ConID > 0 {
			identity += fmt.Sprintf(" (conid %d)", position.Contract.ConID)
		}
		statusRow(env, out, "  Position", fmt.Sprintf("%g %s", position.PositionQuantity, identity))
		statusRow(env, out, "  Reason", strings.TrimSpace(position.Code+": "+position.Reason))
	}
}

// reduceLegState names what happened to a leg: planned, eligible, placed or
// blocked. After a submit a leg that was not placed is blocked.
func reduceLegState(leg rpc.TradeProposalReduceLeg, planOnly, submitted bool) string {
	switch {
	case planOnly && len(leg.Blockers) == 0:
		return "planned"
	case submitted && leg.Placed:
		return "placed"
	case submitted || !leg.SubmitEligible:
		return "blocked"
	}
	return "eligible"
}

// renderReducePortfolioLeg prints one leg with its state, contract, reviewed
// terms, token and, once placed, its order reference.
func renderReducePortfolioLeg(env *Env, out io.Writer, leg rpc.TradeProposalReduceLeg, state string) {
	head := strings.TrimSpace(fmt.Sprintf("%s %d %s", leg.Action, leg.ReduceQuantity, leg.Symbol))
	if leg.Action == "" {
		head = leg.Symbol
	}
	fmt.Fprintf(out, "  %s  [%s]\n", head, state)
	if leg.Contract != nil {
		statusRow(env, out, "  contract", strings.TrimSpace(queuedContractLabel(*leg.Contract)+" · expires "+leg.Contract.Expiry+fmt.Sprintf(" · ×%d", leg.Contract.Multiplier)))
	}
	if leg.Notional != 0 {
		statusRow(env, out, "  notional", formatProposalMoney(leg.Notional, leg.NotionalCurrency))
	}
	if leg.PreviewToken != "" {
		literalStatusRow(env, out, "  token", leg.PreviewToken)
	}
	renderReduceTerms(env, out, "  ", leg.Terms)
	if leg.OrderRef != "" {
		statusRow(env, out, "  order ref", leg.OrderRef)
	}
	if leg.SentOn == rpc.ReduceSentOnRecheck {
		statusRow(env, out, "  checked", "again before it was sent, at the reviewed terms: an earlier fill had changed the portfolio")
	}
	if leg.Place != nil && leg.Place.OCAGroup != "" {
		statusRow(env, out, "  OCA group", fmt.Sprintf("%s (type %d)", leg.Place.OCAGroup, leg.Place.OCAType))
	}
	printTradingBlockers(out, "      ", leg.Blockers)
}

func runProposalsIgnore(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals ignore")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	reason := fs.String("reason", "", "ignore reason")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fail(env, "proposals ignore: usage is `canary proposals ignore KEY [REVISION]`")
	}
	params := rpc.TradeProposalIgnoreParams{Key: fs.Arg(0), Reason: strings.TrimSpace(*reason)}
	if fs.NArg() == 2 {
		params.Revision = fs.Arg(1)
	}
	var res rpc.TradeProposalIgnoreResult
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsIgnore, params, &res); err != nil {
		return fail(env, "proposals ignore: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	if !res.Accepted {
		return fail(env, "proposals ignore: %s", res.Message)
	}
	fmt.Fprintf(env.Stdout, "Ignored %s (%s)\n", res.Key, res.Message)
	return 0
}

// runProposalsVeto stops the pending pre-authorised submission for one
// proposal key. The daemon accepts only human origins; an agent session is
// refused with a clear error, the same rule as freeze.
func runProposalsVeto(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals veto")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	reason := fs.String("reason", "", "veto reason")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fail(env, "proposals veto: usage is `canary proposals veto KEY [REVISION]`")
	}
	params := rpc.TradeProposalVetoParams{Key: fs.Arg(0), Reason: strings.TrimSpace(*reason), Origin: env.Origin}
	if fs.NArg() == 2 {
		params.Revision = fs.Arg(1)
	}
	var res rpc.TradeProposalVetoResult
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsVeto, params, &res); err != nil {
		return fail(env, "proposals veto: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	if !res.Accepted {
		return fail(env, "proposals veto: %s", nonEmpty(res.Message, "not accepted"))
	}
	fmt.Fprintf(env.Stdout, "Vetoed %s (%s)\n", res.Key, res.Message)
	return 0
}

func renderProposalStatusText(env *Env, st *rpc.AutoTradeStatus) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Canary Protection Proposals  %s\n", env.statusBadge(statusConcern{Text: strings.ToUpper(nonEmpty(st.Policy.Status, "unknown")), Level: statusConcernNotice}))
	statusRow(env, out, "Proposals", fmt.Sprint(st.ProposalsEnabled))
	statusRow(env, out, "Fast path", fmt.Sprint(st.FastPathEnabled))
	statusRow(env, out, "Policy", fmt.Sprintf("%s v%d %s", st.Policy.PolicyID, st.Policy.PolicyVersion, st.Policy.Fingerprint.Key))
	if len(st.PreAuthorised) > 0 {
		deferred := ""
		if st.AutomaticDeferred > 0 {
			deferred = fmt.Sprintf(", %d deferred by the freeze", st.AutomaticDeferred)
		}
		statusRow(env, out, "Pre-authorised", fmt.Sprintf("%s (veto window %s, %d pending%s)", strings.Join(st.PreAuthorised, ", "), nonEmpty(st.VetoWindow, "30m0s"), st.AutomaticPending, deferred))
	} else if len(st.PreAuthorisedDisarmed) > 0 {
		statusRow(env, out, "Pre-authorised", "none while nothing is armed; "+strings.Join(st.PreAuthorisedDisarmed, ", ")+" wait for you until Protection or Fully armed is confirmed on your device")
	} else {
		statusRow(env, out, "Pre-authorised", "none; every submission is a human instruction")
	}
	if len(st.Blockers) > 0 {
		fmt.Fprintln(out, "Blockers:")
		printTradingBlockers(out, "  ", st.Blockers)
	}
	fmt.Fprintln(out)
}

// printTradingBlockers renders blockers with their remediation action: under
// market stress the action text is the difference between a dead end and the
// next command to run.
func printTradingBlockers(out io.Writer, indent string, blockers []rpc.TradingBlocker) {
	for _, b := range blockers {
		fmt.Fprintf(out, "%s- %s: %s\n", indent, b.Code, b.Message)
		if b.Action != "" {
			fmt.Fprintf(out, "%s  action: %s\n", indent, b.Action)
		}
	}
}

func renderProposalsDetailsDisplay(env *Env, snap *rpc.TradeProposalSnapshot) {
	var buf bytes.Buffer
	copyEnv := *env
	copyEnv.Stdout = &buf
	copyEnv.Color = false
	renderProposalsText(&copyEnv, snap)
	displayWrapped(env, buf.String())
}

func renderProposalsText(env *Env, snap *rpc.TradeProposalSnapshot) {
	out := env.Stdout
	fmt.Fprintln(out)
	queued := ""
	if snap.Counts.Queued > 0 {
		queued = fmt.Sprintf(" (%d queued for the open)", snap.Counts.Queued)
	}
	fmt.Fprintf(out, "Canary Protection Proposals  %d actionable / %d total%s\n", snap.Counts.Actionable, snap.Counts.Total, queued)
	statusRow(env, out, "Revision", snap.Revision)
	statusRow(env, out, "Policy", fmt.Sprintf("%s v%d", snap.PolicyID, snap.PolicyVersion))
	statusRow(env, out, "Theta/day", fmt.Sprintf("%.2f", snap.Counts.ThetaPerDay))
	if budget := formatProposalBudgetStatus(snap.BudgetReduction); budget != "" {
		statusRow(env, out, "Budget", budget)
		renderProposalBudgetPlan(out, snap.BudgetReduction)
	}
	if m := formatProposalMandateStatus(snap.MandateReduction); m != "" {
		statusRow(env, out, "Mandate", m)
	}
	if label, value := formatIndexLoss(snap.IndexLoss, snap.BaseCurrency); value != "" {
		statusRow(env, out, label, value)
	}
	printTradingBlockers(out, "  ", snap.Blockers)
	var shadow, sweep, leveling []rpc.TradeProposal
	for _, p := range snap.Proposals {
		if p.Bucket == rpc.TradeProposalBucketCashSweep {
			sweep = append(sweep, p)
			continue
		}
		if p.Bucket == rpc.TradeProposalBucketCurrencyLeveling {
			leveling = append(leveling, p)
			continue
		}
		if p.Shadow {
			shadow = append(shadow, p)
			continue
		}
		renderProposalRow(env, out, &p, snap.BaseCurrency)
	}
	// Shadow rows are observation, not an offer: they sit under their own
	// heading so nobody reads them as work, and the heading says what happens
	// to a preview.
	if len(shadow) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  Shadow (budget reduction)  %d %s listed for observation; preview and submit refuse them\n", len(shadow), pluralWord(len(shadow), "row", "rows"))
		for _, p := range shadow {
			renderProposalRow(env, out, &p, snap.BaseCurrency)
		}
	}
	renderCashSweepSection(env, out, snap.CashSweep, sweep)
	renderCurrencyLevelingSection(env, out, snap.CurrencyLeveling, leveling)
	fmt.Fprintln(out)
}

// formatIndexLoss is the one-line index-fall figure shared by the reduce
// plan, the proposal list and each row: what the book loses in the fall now
// and after the orders fill, or why that is unknown. Empty when absent.
func formatIndexLoss(il *rpc.IndexLoss, ccy string) (label, value string) {
	switch {
	case il == nil:
		return "", ""
	case il.IndexLossBeforeBase != nil && il.IndexLossAfterBase != nil:
		return fmt.Sprintf("Index -%.0f%%", il.IndexShockPct), formatStressMove(*il.IndexLossBeforeBase, *il.IndexLossAfterBase, ccy)
	case il.IndexLossUnknown != "":
		return "Index loss", "unknown: " + il.IndexLossUnknown
	}
	return "", ""
}

// formatIndexRise is the reduce plan's index-rise figure, the fall's other
// side. Empty when absent, or unknown for the reason the fall already gave.
func formatIndexRise(il *rpc.IndexLoss, ccy string) (label, value string) {
	switch {
	case il == nil:
		return "", ""
	case il.IndexRiseLossBeforeBase != nil && il.IndexRiseLossAfterBase != nil:
		return fmt.Sprintf("Index +%.0f%%", il.IndexRisePct), formatStressMove(*il.IndexRiseLossBeforeBase, *il.IndexRiseLossAfterBase, ccy)
	case il.IndexRiseLossUnknown != "" && il.IndexRiseLossUnknown != il.IndexLossUnknown:
		return "Index rise", "unknown: " + il.IndexRiseLossUnknown
	}
	return "", ""
}

// formatStressMove says what a stress does to the book now and after the
// orders fill; a negative loss is a gain and reads as one.
func formatStressMove(before, after float64, ccy string) string {
	side := func(loss float64) (string, string) {
		if loss < 0 {
			return "gains", formatProposalMoney(-loss, ccy)
		}
		return "loses", formatProposalMoney(loss, ccy)
	}
	bVerb, bAmount := side(before)
	aVerb, aAmount := side(after)
	if aVerb == bVerb {
		return bVerb + " " + bAmount + " now, " + aAmount + " after"
	}
	return bVerb + " " + bAmount + " now, " + aVerb + " " + aAmount + " after"
}

func renderProposalRow(env *Env, out io.Writer, p *rpc.TradeProposal, snapBaseCurrency string) {
	state := "ready"
	if len(p.Blockers) > 0 {
		state = "blocked"
	}
	if p.Shadow {
		state = "shadow"
	}
	head := fmt.Sprintf("%s  %s  %s %d %s", p.Key, p.Bucket, p.Action, p.Quantity, p.Symbol)
	if p.OrderType != "" {
		head += "  " + p.OrderType
	}
	if p.Trail != nil {
		head += " " + formatOrderTrail(p.Trail)
	}
	fmt.Fprintf(out, "  %s  %s  [%s]%s\n", head, p.Reason, state, formatProposalAutomaticColumn(p.Automatic))
	if posLine := formatProposalPositionLine(env, p); posLine != "" {
		fmt.Fprintf(out, "      Position   %s\n", posLine)
	}
	if optionExit := formatProposalOptionExit(p.OptionExit); optionExit != "" {
		fmt.Fprintf(out, "      Option exit: %s\n", optionExit)
	}
	if unit := formatProposalUnit(p.Unit); unit != "" {
		fmt.Fprintf(out, "      Unit:        %s\n", unit)
	}
	if budget := formatProposalBudget(p.Budget); budget != "" {
		fmt.Fprintf(out, "      Budget:      %s\n", budget)
	}
	if m := formatProposalMandate(p.Mandate); m != "" {
		fmt.Fprintf(out, "      Mandate:     %s\n", m)
	}
	if label, value := formatIndexLoss(p.IndexLoss, snapBaseCurrency); value != "" {
		fmt.Fprintf(out, "      %-12s %s\n", label+":", value)
	}
	if sizing := formatProposalTrailSizing(p.TrailSizing); sizing != "" {
		fmt.Fprintf(out, "      Trail sizing: %s\n", sizing)
	}
	renderProposalRiskTicket(env, out, p)
	for _, d := range p.Details {
		fmt.Fprintf(out, "      %s\n", d)
	}
	if readiness := formatProposalReadiness(p.Readiness, proposalSendsByDefault(*p)); readiness != "" {
		fmt.Fprintf(out, "      Readiness:   %s\n", readiness)
	}
	printTradingBlockers(out, "      ", p.Blockers)
}

// proposalSendsByDefault reports whether something sends the row at its
// default send time without a further hand: a queued authorisation, a
// pre-authorised bucket's scheduler, or the standing-mandate controller for
// the core's row. Every other row's time is the earliest a hand may send.
func proposalSendsByDefault(p rpc.TradeProposal) bool {
	return p.Queued != nil || p.Automatic != nil && p.Automatic.PreAuthorised || rpc.StrategyRowBucket(p.Bucket)
}

// formatProposalReadiness is the one-line readiness of a row or refusal in
// local time; empty when the row is ready or carries no readiness. The send
// time reads "default send" when something sends the row then by itself and
// "earliest send" when only a hand would.
func formatProposalReadiness(r *rpc.TradeProposalReadiness, sendsByDefault bool) string {
	if r == nil || r.Code == "" || r.Code == rpc.ReadinessReady {
		return ""
	}
	parts := []string{strings.ReplaceAll(r.Code, "_", " ")}
	if r.MarketLabel != "" && r.SessionState != "" && r.SessionState != rpc.ReadinessSessionUnknown {
		parts = append(parts, r.MarketLabel+" "+strings.ReplaceAll(r.SessionState, "_", " "))
	}
	if r.OpensAt != nil && r.SessionState != rpc.ReadinessSessionOpen {
		parts = append(parts, "opens "+r.OpensAt.Local().Format("Mon 2 Jan 15:04 MST"))
	}
	if r.DefaultSendAt != nil {
		label := "earliest send "
		if sendsByDefault {
			label = "default send "
		}
		send := label + r.DefaultSendAt.Local().Format("15:04 MST")
		switch {
		case r.StressOpen:
			send += " (stress open: options wait 30 minutes)"
		case r.StressOpenExempt:
			send += " (stress open: exits keep 15 minutes)"
		}
		parts = append(parts, send)
	}
	if r.Message != "" && r.Code == rpc.ReadinessNotExecutable {
		parts = append(parts, r.Message)
	}
	return strings.Join(parts, " · ")
}

// formatProposalBudgetStatus is the one-line account of the premium budget
// governor for the list header: mode, state, and the measured share when the
// gates were open.
func formatProposalBudgetStatus(st *rpc.TradeProposalBudgetStatus) string {
	if st == nil {
		return ""
	}
	parts := append([]string{st.Mode}, formatProposalBudgetGate(st)...)
	parts = append(parts, strings.ReplaceAll(st.State, "_", " "))
	if st.MeasuredPctOfRiskCapital != nil {
		parts = append(parts, fmt.Sprintf("premium %.1f%% of risk capital (caps %.0f%% total, %.0f%% per line)", *st.MeasuredPctOfRiskCapital, st.PremiumAtRiskPctOfRiskCapital, st.PerLinePctOfRiskCapital))
	}
	if st.ProtectionLegs > 0 {
		parts = append(parts, fmt.Sprintf("%d protection %s left out", st.ProtectionLegs, pluralWord(st.ProtectionLegs, "leg", "legs")))
	}
	if st.Reason != "" && st.MeasuredPctOfRiskCapital == nil {
		parts = append(parts, st.Reason)
	}
	return strings.Join(parts, " · ")
}

// formatProposalBudget names the cap that selected the row, the measured
// values, the excess and the row's place in the order.
func formatProposalBudget(b *rpc.TradeProposalBudget) string {
	if b == nil {
		return ""
	}
	var parts []string
	if b.LineExcessBase != nil {
		parts = append(parts, fmt.Sprintf("line %.1f%% > %.0f%% cap (excess %s, %d ct)", b.LinePctOfRiskCapital, b.PerLinePctOfRiskCapital, formatProposalMoney(*b.LineExcessBase, b.BaseCurrency), b.ContractsPerLine))
	} else {
		parts = append(parts, fmt.Sprintf("line %.1f%% of risk capital", b.LinePctOfRiskCapital))
	}
	if b.TotalExcessBase != nil {
		total := fmt.Sprintf("total %.1f%% > %.0f%% cap (excess %s)", b.TotalPctOfRiskCapital, b.PremiumAtRiskPctOfRiskCapital, formatProposalMoney(*b.TotalExcessBase, b.BaseCurrency))
		if b.Order > 0 {
			total += fmt.Sprintf(", %s in order, %d ct", ordinal(b.Order), b.ContractsTotal)
		}
		parts = append(parts, total)
	}
	return strings.Join(parts, " · ")
}

func ordinal(n int) string {
	switch {
	case n%100 >= 11 && n%100 <= 13:
		return fmt.Sprintf("%dth", n)
	case n%10 == 1:
		return fmt.Sprintf("%dst", n)
	case n%10 == 2:
		return fmt.Sprintf("%dnd", n)
	case n%10 == 3:
		return fmt.Sprintf("%drd", n)
	default:
		return fmt.Sprintf("%dth", n)
	}
}

// formatProposalAutomaticColumn is the short pre-authorisation column on a
// list row: nothing for an ordinary row, the countdown or outcome for a
// pre-authorised one.
func formatProposalAutomaticColumn(a *rpc.TradeProposalAutomatic) string {
	if a == nil || !a.PreAuthorised {
		return ""
	}
	switch a.State {
	case rpc.TradeProposalAutomaticPending:
		if a.RestartRetry {
			return "  auto: not sent before the daemon restarted; places itself once more unless vetoed"
		}
		if !a.HeldAt.IsZero() {
			return "  auto: held while a hand order placed or modified since this proposal appeared works at the broker; places itself once it settles unless vetoed"
		}
		if a.LatchSkippedWindow {
			return "  auto: placing now (brake latched)"
		}
		return "  auto: places itself at " + a.SubmitAt.UTC().Format("15:04 MST") + " unless vetoed"
	case rpc.TradeProposalAutomaticDeferred:
		return "  auto: deferred by the trading freeze; places itself once the freeze is lifted unless vetoed"
	case rpc.TradeProposalAutomaticSubmitting:
		return "  auto: placing"
	case rpc.TradeProposalAutomaticSubmitted:
		return "  auto: placed " + a.SubmittedAt.UTC().Format("15:04 MST")
	case rpc.TradeProposalAutomaticVetoed:
		return "  auto: vetoed"
	case rpc.TradeProposalAutomaticFailed:
		return "  auto: not placed (" + nonEmpty(a.Reason, "failed") + ")"
	case rpc.TradeProposalAutomaticSuperseded:
		return "  auto: superseded"
	default:
		return "  auto: pre-authorised, waiting for an unblocked row"
	}
}

func formatProposalTrailSizing(sizing *rpc.TradeProposalTrailSizing) string {
	if sizing == nil {
		return ""
	}
	chosen := sizing.ChosenPct
	if chosen <= 0 {
		return ""
	}
	rangeText := ""
	if sizing.PolicyMinPct > 0 && sizing.PolicyMaxPct > 0 {
		rangeText = fmt.Sprintf("dynamic range %.1f-%.1f%%, ", sizing.PolicyMinPct, sizing.PolicyMaxPct)
	}
	if strings.EqualFold(strings.TrimSpace(sizing.Method), "option-profit-lock-v1") {
		source := strings.TrimSpace(sizing.SelectedBy)
		if source == "" || source == "policy_default" {
			source = "policy"
		} else {
			source = strings.ReplaceAll(source, "_", " ")
		}
		rangeText = ""
		if sizing.PolicyMinPct > 0 && sizing.PolicyMaxPct > 0 {
			rangeText = fmt.Sprintf("; policy bounds %.1f-%.1f%%", sizing.PolicyMinPct, sizing.PolicyMaxPct)
		}
		return fmt.Sprintf("native %.1f%% premium trail selected by %s%s", chosen, source, rangeText)
	}
	if sizing.Fallback {
		fallback := sizing.PolicyFallbackPct
		if fallback <= 0 {
			fallback = chosen
		}
		return fmt.Sprintf("%s%.1f%% fallback trail used (dynamic stop unavailable; %.1f%% policy fallback)", rangeText, chosen, fallback)
	}
	source := strings.TrimSpace(sizing.SelectedBy)
	if source == "" {
		source = "policy"
	}
	suffix := ""
	if sizing.Capped && sizing.PolicyMaxPct > 0 {
		suffix = fmt.Sprintf(", capped at %.1f%%", sizing.PolicyMaxPct)
	}
	return fmt.Sprintf("%schosen %.1f%% by %s%s", rangeText, chosen, source, suffix)
}

func formatProposalOptionExit(exit *rpc.TradeProposalOptionExit) string {
	if exit == nil {
		return ""
	}
	var parts []string
	if exit.ReturnPct != nil {
		parts = append(parts, fmt.Sprintf("premium %+.1f%% vs cost", *exit.ReturnPct))
	}
	switch exit.Kind {
	case "loss_exit":
		if exit.LossExitPct > 0 {
			parts = append(parts, fmt.Sprintf("full-close line -%.1f%%", exit.LossExitPct))
		}
		parts = append(parts, "event-driven DAY patient midpoint limit; may remain unfilled; no resting loss stop")
	case "expiry_close":
		if exit.UnderlyingPrice != nil {
			parts = append(parts, fmt.Sprintf("in the money at underlying %.2f", *exit.UnderlyingPrice))
		}
		parts = append(parts, fmt.Sprintf("expiry window %d DTE", exit.ExpiryCloseDTE),
			"DAY patient midpoint limit close avoids exercise at expiry; may remain unfilled")
	case "profit_trail":
		if exit.ProfitArmGainPct > 0 {
			parts = append(parts, fmt.Sprintf("armed at +%.1f%%", exit.ProfitArmGainPct))
		}
		if exit.HighWaterPerShare != nil {
			parts = append(parts, fmt.Sprintf("trails from high water %.2f", *exit.HighWaterPerShare))
		}
		if exit.InitialLockedGainPct != nil {
			parts = append(parts, fmt.Sprintf("initial lock %+.1f%%", *exit.InitialLockedGainPct))
		} else if exit.LockedGainPct > 0 {
			parts = append(parts, fmt.Sprintf("minimum initial lock +%.1f%%", exit.LockedGainPct))
		}
		parts = append(parts, "DAY TRAIL LIMIT")
	case "profit_take":
		if exit.HighWaterPerShare != nil {
			parts = append(parts, fmt.Sprintf("trail from high water %.2f hit", *exit.HighWaterPerShare))
		}
		parts = append(parts, "DAY patient midpoint limit close; may remain unfilled")
	case "review":
		// A measured row is held back by a rule its blocker names; only an
		// unmeasured one lacks evidence.
		if exit.ReturnPct != nil {
			parts = append(parts, "held; blocked")
		} else {
			parts = append(parts, "exact-contract exit evidence unavailable; blocked")
		}
	}
	if exit.DTE >= 0 {
		parts = append(parts, fmt.Sprintf("%d DTE", exit.DTE))
	}
	return strings.Join(parts, " · ")
}

func renderProposalPreviewText(env *Env, res *rpc.TradeProposalPreviewResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Proposal Preview  accepted=%v submit_eligible=%v\n", res.Accepted, res.SubmitEligible)
	statusRow(env, out, "Proposal", res.Proposal.Key)
	statusRow(env, out, "Token ID", res.PreviewTokenID)
	renderProposalOrderPreview(env, out, res.Preview)
	if readiness := formatProposalReadiness(res.Readiness, proposalSendsByDefault(res.Proposal)); readiness != "" {
		statusRow(env, out, "Readiness", readiness)
	}
	printTradingBlockers(out, "  ", res.Blockers)
	fmt.Fprintln(out)
}

// renderProposalOrderPreview shows what the user is one submit away from
// placing: the bound draft (incl. trail spec), live quote, position impact,
// and the broker WhatIf verdict with its failure detail when present.
func renderProposalOrderPreview(env *Env, out io.Writer, p *rpc.TradeProposalOrderPreview) {
	if p == nil {
		return
	}
	statusRow(env, out, "Draft", formatOrderDraftSummary(p.Draft))
	statusRow(env, out, "Notional", fmt.Sprintf("%.2f", p.Notional))
	statusRow(env, out, "Position", formatPositionChange(p.Position.Before, p.Position.After, p.Position.Effect))
	statusRow(env, out, "Quote", formatOrderPreviewQuote(p.Quote))
	renderProtectionRiskFields(env, out, p.Draft.Trail, p.Draft.TIF, p.Draft.Contract.Currency, p.ExecutionSemantics, p.StopRisk, nil)
	statusRow(env, out, "WhatIf", fmt.Sprintf("%s (required=%v)", p.WhatIf.Status, p.WhatIf.RequiredForSubmit))
	if p.WhatIf.Message != "" {
		statusRow(env, out, "WhatIf detail", p.WhatIf.Message)
	}
	if p.WhatIf.Action != "" {
		statusRow(env, out, "WhatIf action", p.WhatIf.Action)
	}
	renderCashSweepEconomicsAdvice(env, out, p.CashSweepEconomics)
	if len(p.Warnings) > 0 {
		fmt.Fprintln(out, "Warnings:")
		for _, w := range p.Warnings {
			fmt.Fprintf(out, "  - %s: %s\n", w.Code, w.Message)
			if w.Action != "" {
				fmt.Fprintf(out, "    action: %s\n", w.Action)
			}
		}
	}
}

func renderProposalRiskTicket(env *Env, out io.Writer, p *rpc.TradeProposal) {
	if p == nil {
		return
	}
	renderProtectionRiskFields(env, out, p.Trail, p.TIF, p.Contract.Currency, p.ExecutionSemantics, p.StopRisk, p.StopLadder)
}

func renderProtectionRiskFields(env *Env, out io.Writer, trail *rpc.OrderTrailSpec, tif, currency string, sem *rpc.TradeProposalExecutionSemantics, risk *rpc.TradeProposalStopRisk, ladder []rpc.TradeProposalStopLadderStep) {
	ticket := proposalRiskTicketParts(trail, tif, currency, sem)
	if len(ticket) > 0 {
		statusRow(env, out, "Risk ticket", strings.Join(ticket, " | "))
	}
	if riskLine := formatProposalStopRisk(risk, currency); riskLine != "" {
		statusRow(env, out, "Estimated loss", riskLine)
	}
	if gapLine := formatProposalGapScenario(risk, currency); gapLine != "" {
		statusRow(env, out, "Gap scenario", gapLine)
	}
	if ladderLine := formatProposalStopLadder(ladder, currency); ladderLine != "" {
		statusRow(env, out, "Stop ladder", ladderLine)
	}
	for _, warning := range proposalRiskWarnings(sem, risk) {
		statusRow(env, out, "Warning", warning)
	}
}

func proposalRiskTicketParts(trail *rpc.OrderTrailSpec, tif, currency string, sem *rpc.TradeProposalExecutionSemantics) []string {
	var parts []string
	if trail != nil && trail.InitialStopPrice > 0 {
		parts = append(parts, "stop "+formatProposalMoney(trail.InitialStopPrice, currency))
	}
	if offset := formatProposalTrailOffset(trail, currency); offset != "" {
		parts = append(parts, "offset "+offset)
	}
	if tif = strings.TrimSpace(tif); tif != "" {
		parts = append(parts, "TIF "+strings.ToUpper(tif))
	}
	if trigger := formatProposalExecutionTrigger(sem); trigger != "" {
		parts = append(parts, trigger)
	}
	return parts
}

func formatProposalTrailOffset(trail *rpc.OrderTrailSpec, currency string) string {
	if trail == nil {
		return ""
	}
	if trail.TrailingAmount != nil {
		return formatProposalMoney(*trail.TrailingAmount, currency)
	}
	if trail.TrailingPercent != nil {
		return fmt.Sprintf("%.2f%%", *trail.TrailingPercent)
	}
	return ""
}

func formatProposalExecutionTrigger(sem *rpc.TradeProposalExecutionSemantics) string {
	if sem == nil {
		return ""
	}
	label := strings.TrimSpace(sem.TriggerMethodLabel)
	if label == "" {
		label = formatOrderTriggerMethod(sem.TriggerMethod)
	}
	if label == "" {
		return ""
	}
	if sem.ReferenceSide != "" && sem.ReferencePrice != nil {
		return fmt.Sprintf("trigger %s on %s %s", label, sem.ReferenceSide, formatProposalMoney(*sem.ReferencePrice, ""))
	}
	if sem.ReferenceSide != "" {
		return fmt.Sprintf("trigger %s on %s", label, sem.ReferenceSide)
	}
	return "trigger " + label
}

func formatProposalStopRisk(risk *rpc.TradeProposalStopRisk, fallbackCurrency string) string {
	if risk == nil || risk.EstimatedLoss == nil {
		return ""
	}
	currency := nonEmpty(strings.TrimSpace(risk.Currency), fallbackCurrency)
	parts := []string{formatProposalMoney(*risk.EstimatedLoss, currency)}
	if risk.EstimatedLossBase != nil && risk.BaseCurrency != "" && !strings.EqualFold(risk.BaseCurrency, currency) {
		parts = append(parts, formatProposalMoney(*risk.EstimatedLossBase, risk.BaseCurrency))
	}
	if risk.EstimatedLossPctNLV != nil {
		parts = append(parts, fmt.Sprintf("%.2f%% NLV", *risk.EstimatedLossPctNLV))
	}
	if risk.DistancePct != nil {
		parts = append(parts, fmt.Sprintf("%.2f%% stop distance", *risk.DistancePct))
	}
	return strings.Join(parts, " | ")
}

func formatProposalGapScenario(risk *rpc.TradeProposalStopRisk, fallbackCurrency string) string {
	if risk == nil || risk.GapScenario == nil {
		return ""
	}
	gap := risk.GapScenario
	currency := nonEmpty(strings.TrimSpace(risk.Currency), fallbackCurrency)
	parts := []string{}
	if gap.AssumedExecutionPrice != nil {
		parts = append(parts, fmt.Sprintf("%.1f%% beyond stop at %s", gap.GapPct, formatProposalMoney(*gap.AssumedExecutionPrice, currency)))
	}
	if gap.EstimatedLoss != nil {
		parts = append(parts, "loss "+formatProposalMoney(*gap.EstimatedLoss, currency))
	}
	if gap.EstimatedLossBase != nil && risk.BaseCurrency != "" && !strings.EqualFold(risk.BaseCurrency, currency) {
		parts = append(parts, formatProposalMoney(*gap.EstimatedLossBase, risk.BaseCurrency))
	}
	if gap.EstimatedLossPctNLV != nil {
		parts = append(parts, fmt.Sprintf("%.2f%% NLV", *gap.EstimatedLossPctNLV))
	}
	return strings.Join(parts, " | ")
}

func formatProposalStopLadder(ladder []rpc.TradeProposalStopLadderStep, fallbackCurrency string) string {
	if len(ladder) == 0 {
		return ""
	}
	parts := make([]string, 0, min(len(ladder), 5))
	for _, step := range ladder {
		if step.StopPrice == nil {
			continue
		}
		label := strings.TrimSpace(step.Label)
		if label == "" {
			label = strings.TrimSpace(step.Kind)
		}
		if label == "" {
			label = "step"
		}
		parts = append(parts, fmt.Sprintf("%s %s", label, formatProposalMoney(*step.StopPrice, fallbackCurrency)))
		if len(parts) == 5 {
			break
		}
	}
	return strings.Join(parts, " | ")
}

func proposalRiskWarnings(sem *rpc.TradeProposalExecutionSemantics, risk *rpc.TradeProposalStopRisk) []string {
	var warnings []string
	if sem != nil {
		switch sem.PriceGuarantee {
		case "stop_price_is_not_execution_price":
			warnings = append(warnings, "TRAIL converts to a market order when triggered; stop price is not the execution price.")
		case "stop_limit_can_leave_position_unfilled":
			warnings = append(warnings, "TRAIL LIMIT converts to a limit order when triggered; the position can remain open if the limit does not fill.")
		}
	}
	if risk != nil {
		warnings = append(warnings, risk.WarningCodes...)
	}
	return warnings
}

// formatProposalPositionLine renders holding-level decision context for a
// proposal: position size, market value and its share of NLV, and today's P&L
// move colored by sign. This is the exposure being acted on — distinct from the
// order size in the proposal head — so a human can judge the trade in context.
// Empty when the daemon attached no position context.
func formatProposalPositionLine(env *Env, p *rpc.TradeProposal) string {
	var parts []string
	// A share/contract count is exact only for a single-instrument proposal.
	// Risk reduction acts on a whole single-name group (stock + options), so a
	// leg's count would misrepresent the size the dollar market value reports —
	// lead with the dollar exposure there instead.
	if qty := p.PositionQuantity; qty != 0 && p.Bucket != rpc.TradeProposalBucketRiskReduction {
		if qty < 0 {
			qty = -qty
		}
		parts = append(parts, fmt.Sprintf("held %g %s", qty, positionUnit(p.SecType)))
	}
	if p.PositionMarketValue != 0 {
		mv := formatProposalMoney(p.PositionMarketValue, p.Contract.Currency)
		if p.MarketValuePctNLV != nil {
			mv += fmt.Sprintf(" (%.1f%% NLV)", *p.MarketValuePctNLV)
		}
		parts = append(parts, mv)
	}
	if p.PositionDayChangeMoney != nil {
		parts = append(parts, "today "+env.formatProposalDayChange(*p.PositionDayChangeMoney, p.PositionDayChangeCurrency, p.PositionDayChangePct))
	}
	return strings.Join(parts, " · ")
}

func positionUnit(secType string) string {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "OPT", "OPTION":
		return "ct"
	case "BAG":
		return "unit"
	default:
		return "sh"
	}
}

// formatProposalUnit names the legs of a multi-leg unit with their ratio, the
// net premium paid and the net close value the rule measured.
func formatProposalUnit(unit *rpc.TradeProposalUnit) string {
	if unit == nil {
		return ""
	}
	legs := make([]string, 0, len(unit.Legs))
	for _, leg := range unit.Legs {
		side := "long"
		if leg.Ratio < 0 {
			side = "short"
		}
		ratio := leg.Ratio
		if ratio < 0 {
			ratio = -ratio
		}
		quote := "no fresh quote"
		if leg.Bid != nil && leg.Ask != nil {
			quote = fmt.Sprintf("%.2f/%.2f", *leg.Bid, *leg.Ask)
		}
		legs = append(legs, fmt.Sprintf("%s %d×%s %s %g%s %s", side, ratio, leg.Contract.Symbol, leg.Contract.Expiry, leg.Contract.Strike, leg.Contract.Right, quote))
	}
	parts := []string{fmt.Sprintf("%d unit(s) [%s]", unit.Units, strings.Join(legs, "; ")), fmt.Sprintf("net premium paid %.2f/share", unit.CostPerShare)}
	if unit.CloseValuePerShare != nil {
		parts = append(parts, fmt.Sprintf("net close value %.2f/share", *unit.CloseValuePerShare))
	}
	if unit.HighWaterPerShare != nil && unit.ProfitTrailStop != nil {
		parts = append(parts, fmt.Sprintf("trail high %.2f stop %.2f", *unit.HighWaterPerShare, *unit.ProfitTrailStop))
	}
	if unit.StrategyID != "" {
		parts = append(parts, "strategy "+unit.StrategyID)
	} else {
		parts = append(parts, "no combo route")
	}
	return strings.Join(parts, " · ")
}

// formatProposalDayChange renders today's position P&L with an explicit sign and
// green/red color (colorBySign), so direction is legible without relying on
// color alone (NO_COLOR, color-blindness). The percent carries its own sign.
func (e *Env) formatProposalDayChange(money float64, ccy string, pct *float64) string {
	s := formatProposalMoney(money, ccy)
	if money > 0 {
		s = "+" + s
	}
	if pct != nil {
		s += fmt.Sprintf(" (%+.1f%%)", *pct)
	}
	return e.colorBySign(money, s, signPnL)
}

func formatProposalMoney(v float64, currency string) string {
	currency = strings.TrimSpace(currency)
	if currency == "" {
		return fmt.Sprintf("%.2f", v)
	}
	return formatMoneyCcy(v, currency)
}

func renderProposalSubmitText(env *Env, res *rpc.TradeProposalSubmitResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Proposal Submit  accepted=%v\n", res.Accepted)
	statusRow(env, out, "Proposal", res.Proposal.Key)
	statusRow(env, out, "Token ID", res.PreviewTokenID)
	statusRow(env, out, "Order ref", res.OrderRef)
	if res.Place != nil {
		statusRow(env, out, "Broker ID", strconv.Itoa(res.Place.ReservedOrderID))
		statusRow(env, out, "Lifecycle", nonEmpty(res.Place.LifecycleStatus, res.Place.SendState))
		if res.Place.Status != "" {
			statusRow(env, out, "Status", res.Place.Status)
		}
		if res.Place.Message != "" && res.Place.Message != res.Message {
			statusRow(env, out, "Broker message", res.Place.Message)
		}
	}
	if res.Message != "" {
		statusRow(env, out, "Message", res.Message)
	}
	if readiness := formatProposalReadiness(res.Readiness, proposalSendsByDefault(res.Proposal)); readiness != "" {
		statusRow(env, out, "Readiness", readiness)
	}
	printTradingBlockers(out, "  ", res.Blockers)
	fmt.Fprintln(out)
}
