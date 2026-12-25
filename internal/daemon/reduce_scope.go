// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Server) reduceScopeFacts(ctx context.Context, pos *rpc.PositionsResult, p rpc.TradeProposalReducePortfolioParams) reduction.ScopeFacts {
	facts := reduction.ScopeFacts{Betas: map[string]float64{}, Sectors: map[string]string{}}
	if p.MinBeta > 0 {
		if result, _, _, _ := s.currentMandateVerdict(); result != nil && result.Verdict != nil {
			for _, u := range result.Verdict.Underlyings {
				// A name charged for its short history has no measured beta.
				if !u.ShortHistory {
					facts.Betas[normSym(u.Underlying)] = u.Beta
				}
			}
		}
	}
	if len(p.Sectors) > 0 && pos != nil {
		var resolve holdings.ClassificationResolver
		if c := s.gatewayConnector(); c != nil {
			if binding, ok := c.CaptureSession(); ok {
				resolve = s.brokerClassificationResolver(c, binding)
			}
		}
		for key, class := range holdings.ClassifyUnderlyings(ctx, pos, classificationRoute, resolve) {
			facts.Sectors[normSym(key)] = class.Sector
		}
	}
	return facts
}

// reduceMandateInput is the last evaluation's input for a plan's scores.
// With no evaluation since the daemon started, or one under another policy,
// a read's evaluation (it never counts toward the forced reduction's
// streak) measures the book now.
func (s *Server) reduceMandateInput(ctx context.Context) (*mandate.Input, string) {
	input, _, why := s.mandateCurrentInput()
	if input == nil && s.policies.riskPolicies != nil {
		s.evaluateMandate(ctx, true)
		input, _, why = s.mandateCurrentInput()
	}
	return input, why
}

// reduceMandateScores scores a plan on the mandate's measures, on the book
// now and with every planned leg filled: the index stress, fall and rise,
// and the loss measure against the loss room (a plan is scored on both sides
// against the loss limit). trades maps a
// contract to its signed quantity change.
func (s *Server) reduceMandateScores(ctx context.Context, res *rpc.TradeProposalReducePortfolioResult, trades map[int]float64) {
	input, why := s.reduceMandateInput(ctx)
	if input == nil {
		res.IndexLoss, res.PlanLossMeasure = indexLossUnknown(why), planLossMeasureUnknown(why)
		return
	}
	after := mandatebook.WithTrades(*input, trades)
	res.IndexLoss, res.PlanLossMeasure = indexLossBetween(*input, after), planLossMeasureBetween(*input, after)
}

// reduceTradeCost is what the planned legs give up to the market: half the
// quoted bid-ask spread of each leg's line, times its units and multiplier,
// in base currency. It reads the legs the scores fill. A line's quote is
// its position row's when the row carries both sides; the broker's
// portfolio stream carries a mark for an option and never a bid or ask, so
// a row without one is quoted by its exact contract, as the hedge's future
// is. The cost is unknown, naming the first line without a two-sided quote
// or base rate, when any lacks one: a partial cost would read as the plan's.
func (s *Server) reduceTradeCost(ctx context.Context, legs []rpc.TradeProposalReduceLeg, pos *rpc.PositionsResult) (*float64, string) {
	if pos == nil {
		return nil, "the positions could not be read"
	}
	rows := map[int]rpc.PositionView{}
	for _, row := range slices.Concat(pos.Stocks, pos.Options) {
		rows[row.ConID] = row
	}
	baseCcy := ""
	if pos.Portfolio != nil {
		baseCcy = pos.Portfolio.BaseCurrency
	}
	total := 0.0
	for _, leg := range legs {
		if leg.ReduceQuantity <= 0 || len(leg.Blockers) > 0 {
			continue
		}
		row, ok := rows[leg.ConID]
		if !ok || leg.ConID <= 0 {
			return nil, leg.Symbol + " has no two-sided quote"
		}
		bid, ask := row.Bid, row.Ask
		if !twoSided(bid, ask) {
			q, err := s.reduceLegQuote(ctx, row)
			if err != nil || q == nil {
				return nil, leg.Symbol + " has no two-sided quote"
			}
			bid, ask = q.Bid, q.Ask
		}
		if !twoSided(bid, ask) {
			return nil, leg.Symbol + " has no two-sided quote"
		}
		mult := 1.0
		if orderbook.WireSecType(row.SecType) == "OPT" {
			mult = float64(bookdelta.OptionMultiplier(row))
		}
		rate, rateOK := bookdelta.BaseRate(row, baseCcy)
		if !rateOK {
			return nil, leg.Symbol + " has no rate to the base currency"
		}
		total += (*ask - *bid) / 2 * float64(leg.ReduceQuantity) * mult * rate
	}
	return &total, ""
}

// twoSided reports a quote with a bid above zero and an ask at or above it.
func twoSided(bid, ask *float64) bool {
	return bid != nil && ask != nil && *bid > 0 && *ask >= *bid
}

// reduceLegQuote reads a planned leg's line by its exact contract, within
// the budget the hedge's future is read in.
func (s *Server) reduceLegQuote(ctx context.Context, row rpc.PositionView) (*rpc.Quote, error) {
	contract := orderbook.HeldContract(row, orderbook.WireSecType(row.SecType))
	if s.testSeams.reduceLegQuoteForTest != nil {
		return s.testSeams.reduceLegQuoteForTest(ctx, contract)
	}
	raw, _ := json.Marshal(rpc.QuoteSnapshotParams{Contract: contract, TimeoutMs: reduceLegQuoteTimeoutMs})
	return s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
}

// reduceLegQuoteTimeoutMs bounds one leg's exact-contract quote; the
// hedge's future is read within the same budget (reduceHedgeFuture).
const reduceLegQuoteTimeoutMs = 2000
