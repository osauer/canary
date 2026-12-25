// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// PortfolioTargets is the evidence the portfolio plan's targets are judged on:
// one entry per held stock line and per watched stock not held, and the
// contracts no target names. A line without a rate or a current price is
// incomplete, never zero.
func PortfolioTargets(policy *risk.PortfolioPlanPolicy, acct *rpc.AccountResult, pos *rpc.PositionsResult, watch *rpc.Watchlist, now time.Time) ([]risk.PortfolioTargetEvidence, []rpc.ContractParams) {
	evidence := []risk.PortfolioTargetEvidence{}
	unassigned := []rpc.ContractParams{}
	_, ledger, ledgerWhy := cashplan.LedgerAt(acct, now)
	if ledgerWhy != "" {
		ledger = nil
	}
	configured := func(c rpc.ContractParams) bool {
		return slices.ContainsFunc(policy.Targets, func(t risk.PortfolioPlanTarget) bool {
			return c.SecType == "STK" && t.ConID == c.ConID && t.Symbol == c.Symbol && t.Currency == c.Currency
		})
	}
	for _, p := range pos.Stocks {
		secType := p.SecType
		if rpc.PositionQuotesAsStock(p) {
			secType = "STK"
		}
		c := orderbook.HeldContract(p, secType)
		if !configured(c) {
			unassigned = append(unassigned, c)
		}
		if !rpc.PositionQuotesAsStock(p) {
			continue
		}
		fx, ok := bookdelta.BaseRate(p, acct.BaseCurrency)
		evidence = append(evidence, risk.PortfolioTargetEvidence{ConID: p.ConID, Symbol: p.Symbol, Currency: p.Currency, Quantity: p.Quantity, Mark: p.Mark, FX: fx, Complete: ok && !p.Stale, InUniverse: true})
	}
	for _, w := range watch.Symbols {
		c := rpc.ContractParams{ConID: w.ConID, Symbol: w.Symbol, SecType: w.SecType, Currency: w.Currency, Exchange: w.Exchange}
		if slices.ContainsFunc(pos.Stocks, func(p rpc.PositionView) bool {
			return p.ConID == w.ConID && p.Symbol == w.Symbol && p.Currency == w.Currency
		}) {
			continue
		}
		if !configured(c) {
			unassigned = append(unassigned, c)
		}
		fx := ledger[w.Currency].ExchangeRate
		if w.Currency == acct.BaseCurrency {
			fx = 1
		}
		evidence = append(evidence, risk.PortfolioTargetEvidence{ConID: w.ConID, Symbol: w.Symbol, Currency: w.Currency, FX: fx, Complete: w.ConID > 0 && w.SecType == "STK", InUniverse: true})
	}
	return evidence, unassigned
}
