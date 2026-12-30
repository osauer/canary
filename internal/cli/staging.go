// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// runStaging is `canary staging`: the switch, the status and the staging of
// one order untransmitted in TWS, where a person transmits it.
func runStaging(ctx context.Context, env *Env, args []string) int {
	sub, rest := "status", args
	for i, arg := range args {
		switch arg {
		case "status", "on", "off", "order", "roll", "clear":
			sub = arg
			rest = append(append([]string{}, args[:i]...), args[i+1:]...)
		default:
			continue
		}
		break
	}
	switch sub {
	case "roll":
		return runStagingRoll(ctx, env, rest)
	case "order":
		return runStagingOrder(ctx, env, rest)
	case "on", "off":
		return runStagingSwitch(ctx, env, rest, sub == "on")
	case "clear":
		return runStagingClear(ctx, env, rest)
	}
	fs := flagSet(env, "staging status")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(rest); err != nil {
		return parseExit(err)
	}
	if fs.NArg() > 0 {
		return fail(env, "staging: unknown subcommand %q (status, on, off, order, roll, clear)", fs.Arg(0))
	}
	var res rpc.StagingStatus
	if err := rpc.Call(ctx, env.Conn, api.StagingStatus, rpc.StagingStatusParams{}, &res); err != nil {
		return fail(env, "staging status: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderStagingStatusText(env, &res)
	return 0
}

func runStagingSwitch(ctx context.Context, env *Env, args []string, on bool) int {
	fs := flagSet(env, "staging on|off")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() > 0 {
		return fail(env, "staging: unexpected argument %q", fs.Arg(0))
	}
	var res rpc.StagingStatus
	if err := rpc.Call(ctx, env.Conn, api.StagingSet, rpc.StagingSetParams{Enabled: on, Origin: env.Origin}, &res); err != nil {
		return fail(env, "staging: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderStagingStatusText(env, &res)
	return 0
}

// runStagingClear tells Canary the waiting lines were deleted in TWS, which
// it cannot see. The daemon accepts it from a person at a terminal only.
func runStagingClear(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "staging clear")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() > 0 {
		return fail(env, "staging: unexpected argument %q", fs.Arg(0))
	}
	var res rpc.StagingStatus
	if err := rpc.Call(ctx, env.Conn, api.StagingClear, rpc.StagingClearParams{Origin: env.Origin}, &res); err != nil {
		return fail(env, "staging clear: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderStagingStatusText(env, &res)
	return 0
}

func runStagingOrder(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "staging order")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	limit := fs.Float64("limit", 0, "limit price per share (required)")
	reviewOnly := fs.Bool("review", false, "show Canary's review and stage nothing")
	timeout := fs.Duration("timeout", 5*time.Second, "quote snapshot timeout")
	market := fs.String("market", "", "stock market routing shortcut: us (default), de or uk")
	exchange := fs.String("exchange", "", "IBKR stock exchange override (e.g. SMART, IBIS)")
	primary := fs.String("primary", "", "IBKR primary-exchange hint when routing through SMART")
	currency := fs.String("currency", "", "order currency override (e.g. USD, EUR)")
	expiry := fs.String("expiry", "", "option expiry YYYY-MM-DD; with --strike and --right, stages one option contract on SYMBOL")
	strike := fs.Float64("strike", 0, "option strike")
	right := fs.String("right", "", "option right: C (call) or P (put)")
	class := fs.String("class", "", "option trading class, where the underlying lists more than one (e.g. SPXW)")
	replaces := fs.String("replaces", "", "option buy only: the reference of the staged sale, filled today, whose contracts this buys back")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	rest := fs.Args()
	if len(rest) != 3 {
		return fail(env, "staging order: want `canary staging order buy|sell SYMBOL QTY --limit PRICE [--expiry YYYY-MM-DD --strike K --right C|P]`")
	}
	qty, err := strconv.Atoi(rest[2])
	if err != nil || qty <= 0 {
		return fail(env, "staging order: quantity %q is not a positive whole number", rest[2])
	}
	if *limit <= 0 {
		return fail(env, "staging order: --limit PRICE is required; Canary never picks a price for a staged order")
	}
	contract := rpc.ContractParams{Symbol: strings.ToUpper(strings.TrimSpace(rest[1])), SecType: "STK", Market: *market,
		Exchange: *exchange, PrimaryExch: *primary, Currency: *currency}
	switch given := btoi(*expiry != "") + btoi(*strike != 0) + btoi(*right != ""); {
	case given == 3:
		day, err := parseStagingExpiry("--expiry", *expiry)
		if err != nil {
			return fail(env, "staging order: %v", err)
		}
		r, err := parseStagingRight(*right)
		if err != nil {
			return fail(env, "staging order: %v", err)
		}
		if *strike <= 0 {
			return fail(env, "staging order: --strike must be positive")
		}
		contract.SecType, contract.Market, contract.PrimaryExch = "OPT", "", ""
		contract.Expiry, contract.Strike, contract.Right, contract.TradingClass = day, *strike, r, strings.ToUpper(strings.TrimSpace(*class))
	case given > 0:
		return fail(env, "staging order: an option needs --expiry, --strike and --right together")
	case *class != "":
		return fail(env, "staging order: --class applies to an option; give --expiry, --strike and --right with it")
	}
	if strings.TrimSpace(*replaces) != "" && (contract.SecType != "OPT" || !strings.EqualFold(rest[0], rpc.OrderActionBuy)) {
		return fail(env, "staging order: --replaces applies to buying back an option contract; give buy with --expiry, --strike and --right")
	}
	var review rpc.OrderPreviewResult
	if err := rpc.Call(ctx, env.Conn, api.OrderPreview, rpc.OrderPreviewParams{
		Stage:      true,
		BuyBackOf:  strings.TrimSpace(*replaces),
		Action:     rest[0],
		Contract:   contract,
		Quantity:   qty,
		OrderType:  rpc.OrderTypeLMT,
		LimitPrice: limit,
		TIF:        rpc.OrderTIFDay,
		Strategy:   rpc.OrderStrategyExplicitLimit,
		TimeoutMs:  int(timeout.Milliseconds()),
	}, &review); err != nil {
		return fail(env, "staging order: %v", err)
	}
	if strings.TrimSpace(*replaces) != "" && review.Draft.BuyBack == nil {
		// A daemon that does not know buy-backs would stage an ordinary buy.
		return fail(env, "staging order: the running daemon does not support --replaces; restart Canary. Nothing was staged")
	}
	return stageReviewed(ctx, env, "staging order", review, *reviewOnly, *jsonOut)
}

// stageReviewed stages a reviewed order, unless only the review was asked for
// or the broker's check refused it, and prints the outcome.
func stageReviewed(ctx context.Context, env *Env, command string, review rpc.OrderPreviewResult, reviewOnly, jsonOut bool) int {
	stageable := review.SubmitEligible && review.PreviewTokenScope == rpc.OrderTokenScopeStage
	var staged *rpc.OrderStageResult
	if stageable && !reviewOnly {
		var res rpc.OrderStageResult
		if err := rpc.Call(ctx, env.Conn, api.OrderStage, rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: env.Origin}, &res); err != nil {
			return fail(env, "%s: %v", command, err)
		}
		staged = &res
	}
	if jsonOut {
		review.PreviewToken = ""
		return printJSON(env, struct {
			Staged bool                    `json:"staged"`
			Review *rpc.OrderPreviewResult `json:"review"`
			Result *rpc.OrderStageResult   `json:"result,omitempty"`
		}{staged != nil && staged.Staged, &review, staged})
	}
	renderStagingOrderText(env, &review, staged, reviewOnly)
	if staged == nil && !reviewOnly {
		return 1
	}
	return 0
}

// parseStagingExpiry reads an option expiry, given with flag as YYYY-MM-DD
// (or YYYYMMDD), and returns it as the daemon reads it, YYYYMMDD.
func parseStagingExpiry(flag, text string) (string, error) {
	text = strings.TrimSpace(text)
	day, err := time.Parse("2006-01-02", text)
	if err != nil {
		day, err = time.Parse("20060102", text)
	}
	if err != nil {
		return "", fmt.Errorf("%s %q is not a date; give it as YYYY-MM-DD", flag, text)
	}
	return day.Format("20060102"), nil
}

// parseStagingRight reads an option right as C or P.
func parseStagingRight(text string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(text)) {
	case "C", "CALL":
		return "C", nil
	case "P", "PUT":
		return "P", nil
	}
	return "", fmt.Errorf("--right %q is neither C (call) nor P (put)", text)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// stagedDraftOption is the reviewed draft as a staged record, for its
// contract label; ok is false for a stock.
func stagedDraftOption(d rpc.OrderDraft) (rpc.StagedOrder, bool) {
	c := d.Contract
	if !strings.EqualFold(c.SecType, "OPT") {
		return rpc.StagedOrder{}, false
	}
	mult := c.Multiplier
	if mult <= 0 {
		mult = 100
	}
	return rpc.StagedOrder{Symbol: c.Symbol, SecType: "OPT", Expiry: c.Expiry, Strike: c.Strike, Right: c.Right, TradingClass: c.TradingClass,
		LocalSymbol: c.LocalSymbol, ConID: c.ConID, Multiplier: mult, Quantity: d.Quantity, LimitPrice: d.LimitPrice, Currency: c.Currency}, true
}

// optionSale is a staged order a later buy can name with --replaces, so its
// reference is shown.
func optionSale(o rpc.StagedOrder) bool {
	return o.IsOption() && strings.EqualFold(o.Action, rpc.OrderActionSell)
}

func renderStagingOrderText(env *Env, review *rpc.OrderPreviewResult, staged *rpc.OrderStageResult, reviewOnly bool) {
	out := env.Stdout
	fmt.Fprintln(out)
	badge := statusConcern{Text: "NOT STAGED", Level: statusConcernWarn}
	switch {
	case staged != nil && staged.Staged:
		badge = statusConcern{Text: "STAGED IN TWS · NOT PLACED", Level: statusConcernNotice}
	case reviewOnly:
		badge = statusConcern{Text: "REVIEW ONLY", Level: statusConcernNotice}
	}
	fmt.Fprintf(out, "%s  %s\n", env.bold("Canary Staged Order"), env.statusBadge(badge))
	fmt.Fprintln(out)
	if review.Draft.Roll != nil {
		renderStagingRollRows(env, review)
	} else if opt, ok := stagedDraftOption(review.Draft); ok {
		contracts := "contracts"
		if opt.Quantity == 1 {
			contracts = "contract"
		}
		statusRow(env, out, "Order", fmt.Sprintf("%s %d %s %s at limit %s per share, day order", review.Draft.Action, review.Draft.Quantity, contracts,
			opt.ContractLabel(), risk.FormatOrderMoney(review.Draft.LimitPrice, review.Draft.Contract.Currency)))
		contract := fmt.Sprintf("multiplier %d", opt.Multiplier)
		if opt.ConID > 0 {
			contract = fmt.Sprintf("contract ID %d, %s", opt.ConID, contract)
		}
		if strings.TrimSpace(opt.LocalSymbol) != "" {
			contract = strings.TrimSpace(opt.LocalSymbol) + ", " + contract
		}
		statusRow(env, out, "Contract", contract)
		statusRow(env, out, "Account", fmt.Sprintf("%s (%s)", review.Account, review.Mode))
		statusRow(env, out, "Total premium", fmt.Sprintf("%s (%d x %s x %d)", risk.FormatOrderMoney(float64(opt.Quantity)*opt.LimitPrice*float64(opt.Multiplier), opt.Currency),
			opt.Quantity, risk.FormatOrderMoney(opt.LimitPrice, opt.Currency), opt.Multiplier))
		if b := review.Draft.BuyBack; b != nil {
			statusRow(env, out, "Buys back", fmt.Sprintf("%d of the %g sold by %s; the drawdown brake and the order caps do not apply", opt.Quantity, b.Sold, b.SaleRef))
		}
		if staged != nil && staged.Staged && optionSale(staged.Order) {
			statusRow(env, out, "Reference", staged.Order.OrderRef+" (to buy the contracts back today: --replaces)")
		}
	} else {
		statusRow(env, out, "Order", fmt.Sprintf("%s %d %s at limit %s, day order", review.Draft.Action, review.Draft.Quantity,
			review.Draft.Contract.Symbol, risk.FormatOrderMoney(review.Draft.LimitPrice, review.Draft.Contract.Currency)))
		statusRow(env, out, "Account", fmt.Sprintf("%s (%s)", review.Account, review.Mode))
	}
	statusRow(env, out, "Value", risk.FormatOrderMoney(review.Notional, review.NotionalCurrency))
	if review.BaseCurrency != "" && review.BaseCurrency != review.NotionalCurrency {
		statusRow(env, out, "Value (base)", risk.FormatOrderMoney(review.NotionalBase, review.BaseCurrency))
	}
	if review.Draft.Roll == nil { // a roll's rows give each contract's position
		statusRow(env, out, "Position", formatPositionChange(review.Position.Before, review.Position.After, review.Position.Effect))
	}
	statusRow(env, out, "Quote", formatOrderPreviewQuote(review.Quote))
	statusRow(env, out, "Broker check", string(review.WhatIf.Status))
	if len(review.Warnings) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Warnings:")
		for _, w := range review.Warnings {
			fmt.Fprintf(out, "  - %s: %s\n", w.Code, w.Message)
			if w.Action != "" {
				fmt.Fprintf(out, "    action: %s\n", w.Action)
			}
		}
	}
	fmt.Fprintln(out)
	switch {
	case staged != nil && staged.Staged:
		fmt.Fprintf(out, "The order waits in TWS as an untransmitted line on account %s.\n", staged.Order.Account)
		fmt.Fprintln(out, "Nothing is sent to the market until you press Transmit on that line in TWS.")
		fmt.Fprintln(out, "Delete the line there to drop it. Canary cannot see or withdraw it while it waits.")
		fmt.Fprintln(out, "It is a day order: transmitted on a later day it works then, at this limit.")
		fmt.Fprintf(out, "Counted now: %d waiting, %d staged in the last 24 hours.\n", staged.Waiting, staged.Today)
	case reviewOnly:
		fmt.Fprintln(out, "Nothing was staged. Run the command without --review to stage this order in TWS.")
	default:
		fmt.Fprintln(out, "Nothing was staged: the broker's check did not accept this order. See the check and warnings above.")
	}
	fmt.Fprintln(out)
}

func renderStagingStatusText(env *Env, st *rpc.StagingStatus) {
	out := env.Stdout
	fmt.Fprintln(out)
	badge := statusConcern{Text: "ON", Level: statusConcernNotice}
	switch {
	case !st.Enabled:
		badge = statusConcern{Text: "OFF", Level: statusConcernWarn}
	case st.Refusal != "":
		badge = statusConcern{Text: "ON · BLOCKED", Level: statusConcernWarn}
	}
	fmt.Fprintf(out, "%s  %s\n", env.bold("Canary Order Staging"), env.statusBadge(badge))
	fmt.Fprintln(out, "A staged order waits in TWS, untransmitted.")
	fmt.Fprintln(out, "Nothing is sent to the market until you press Transmit there.")
	fmt.Fprintln(out)
	account := "tied to the account TWS is logged into when the first order is staged"
	if st.Account != "" {
		account = fmt.Sprintf("%s (%s)", st.Account, st.Mode)
		if st.AccountFrom == "config" {
			account += ", pinned in config.toml"
		}
	}
	statusRow(env, out, "Account", account)
	if st.MaxWaiting > 0 {
		statusRow(env, out, "Waiting", fmt.Sprintf("%d of at most %d", st.Waiting, st.MaxWaiting))
		statusRow(env, out, "Last 24 hours", fmt.Sprintf("%d of at most %d", st.Today, st.MaxPerDay))
	} else {
		statusRow(env, out, "Waiting", strconv.Itoa(st.Waiting))
		statusRow(env, out, "Last 24 hours", strconv.Itoa(st.Today))
	}
	if st.Refusal != "" {
		statusRow(env, out, "Cannot stage", st.Refusal)
	}
	if len(st.Orders) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Staged orders, newest last:")
		for _, o := range st.Orders {
			state := o.State
			switch {
			case o.State == rpc.StagedOrderWaiting && st.AsOf.Sub(o.StagedAt) >= 24*time.Hour:
				state = "older than 24 hours, no longer counted"
			case o.State == rpc.StagedOrderWaiting:
				state = "waiting in TWS"
			case o.BrokerStatus != "":
				state += " (broker: " + o.BrokerStatus + ")"
			}
			fmt.Fprintf(out, "  %s  %s %d %s limit %s  %s\n", o.StagedAt.Local().Format("2006-01-02 15:04"), o.Action, o.Quantity, o.ContractLabel(),
				risk.FormatOrderMoney(o.LimitPrice, o.Currency), state)
			if optionSale(o) && o.OrderRef != "" {
				fmt.Fprintf(out, "    reference %s\n", o.OrderRef)
			}
		}
	}
	fmt.Fprintln(out)
}
