// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// runStagingRoll is `canary staging roll`: one order that sells a held long
// option and buys one of a later expiry, at a net price paid.
func runStagingRoll(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "staging roll")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	limit := fs.Float64("limit", 0, "net price paid per share: the later option's price less the held one's (required)")
	reviewOnly := fs.Bool("review", false, "show Canary's review and stage nothing")
	timeout := fs.Duration("timeout", 5*time.Second, "quote snapshot timeout")
	fromExpiry := fs.String("from-expiry", "", "expiry of the held option to sell, YYYY-MM-DD")
	fromStrike := fs.Float64("from-strike", 0, "strike of the held option to sell")
	toExpiry := fs.String("to-expiry", "", "later expiry of the option to buy, YYYY-MM-DD")
	toStrike := fs.Float64("to-strike", 0, "strike of the option to buy")
	right := fs.String("right", "", "option right of both: C (call) or P (put)")
	class := fs.String("class", "", "option trading class of both, where the underlying lists more than one (e.g. SPXW)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	rest := fs.Args()
	if len(rest) != 2 {
		return fail(env, "staging roll: want `canary staging roll SYMBOL QTY --from-expiry YYYY-MM-DD --from-strike K --to-expiry YYYY-MM-DD --to-strike K --right C|P --limit NET_PRICE`")
	}
	qty, err := strconv.Atoi(rest[1])
	if err != nil || qty <= 0 {
		return fail(env, "staging roll: quantity %q is not a positive whole number", rest[1])
	}
	if *limit <= 0 {
		return fail(env, "staging roll: --limit NET_PRICE is required and must be above zero: the net price paid per share. Place a roll at zero or for a credit yourself in TWS")
	}
	if *fromStrike <= 0 || *toStrike <= 0 {
		return fail(env, "staging roll: --from-strike and --to-strike are required and must be positive")
	}
	r, err := parseStagingRight(*right)
	if err != nil {
		return fail(env, "staging roll: %v", err)
	}
	contract := func(expiryFlag, expiry string, strike float64) (rpc.ContractParams, error) {
		day, err := parseStagingExpiry(expiryFlag, expiry)
		return rpc.ContractParams{Symbol: strings.ToUpper(strings.TrimSpace(rest[0])), SecType: "OPT", Expiry: day, Strike: strike, Right: r,
			TradingClass: strings.ToUpper(strings.TrimSpace(*class))}, err
	}
	sell, err := contract("--from-expiry", *fromExpiry, *fromStrike)
	if err != nil {
		return fail(env, "staging roll: %v", err)
	}
	buy, err := contract("--to-expiry", *toExpiry, *toStrike)
	if err != nil {
		return fail(env, "staging roll: %v", err)
	}
	var review rpc.OrderPreviewResult
	if err := rpc.Call(ctx, env.Conn, api.OrderPreview, rpc.OrderPreviewParams{
		Stage:      true,
		Action:     rpc.OrderActionBuy,
		Contract:   rpc.ContractParams{Symbol: buy.Symbol, SecType: "BAG"},
		Roll:       &rpc.OptionRollContracts{Sell: sell, Buy: buy},
		Quantity:   qty,
		OrderType:  rpc.OrderTypeLMT,
		LimitPrice: limit,
		TIF:        rpc.OrderTIFDay,
		Strategy:   rpc.OrderStrategyExplicitLimit,
		TimeoutMs:  int(timeout.Milliseconds()),
	}, &review); err != nil {
		return fail(env, "staging roll: %v", err)
	}
	if review.Draft.Roll == nil {
		return fail(env, "staging roll: the running daemon does not support rolls; restart Canary. Nothing was staged")
	}
	return stageReviewed(ctx, env, "staging roll", review, *reviewOnly, *jsonOut)
}

// renderStagingRollRows names a roll's two contracts with what each position
// becomes, the net price paid and whether the drawdown brake let it through.
func renderStagingRollRows(env *Env, review *rpc.OrderPreviewResult) {
	out, d := env.Stdout, review.Draft
	contracts := "contracts"
	if d.Quantity == 1 {
		contracts = "contract"
	}
	money := func(v float64) string { return risk.FormatOrderMoney(v, d.Contract.Currency) }
	statusRow(env, out, "Order", fmt.Sprintf("ROLL %d %s, paying at most %s net per share, one day order", d.Quantity, contracts, money(d.LimitPrice)))
	for _, leg := range []struct {
		name string
		rpc.StrategyOrderLeg
	}{{"Sells", d.Roll.Sell}, {"Buys", d.Roll.Buy}} {
		c := leg.Contract
		statusRow(env, out, leg.name, fmt.Sprintf("%d %s, contract ID %d; held %g now, %g after", leg.Quantity,
			rpc.OptionContractLabel(c.Symbol, c.Expiry, c.Strike, c.Right, c.TradingClass), c.ConID, leg.Before, leg.After))
	}
	statusRow(env, out, "Account", fmt.Sprintf("%s (%s)", review.Account, review.Mode))
	multiplier := d.Roll.Buy.Contract.Multiplier
	statusRow(env, out, "Net price paid", fmt.Sprintf("%s (%d x %s x %d)", money(float64(d.Quantity)*d.LimitPrice*float64(multiplier)), d.Quantity, money(d.LimitPrice), multiplier))
	brake := "no exemption used"
	if slices.ContainsFunc(review.Warnings, func(w rpc.DataWarning) bool { return w.Code == rpc.RollPassesBrakeCode }) {
		brake = "exemption used; an ordinary purchase is refused now"
	}
	statusRow(env, out, "Drawdown brake", brake)
}
