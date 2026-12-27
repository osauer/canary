// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// exactStockSnapshot is a two-sided stock quote as the daemon's own exact read
// builds it: ticks received at `at`, on a feed the broker calls feed.
func exactStockSnapshot(contract rpc.ContractParams, at time.Time, feed string) rpc.OrderQuoteSnapshot {
	s := &Server{now: func() time.Time { return at }}
	q := &rpc.Quote{Symbol: contract.Symbol, Contract: contract, Bid: new(100.0), Ask: new(100.1), DataType: feed, AsOf: at}
	return s.finishExactContractQuote(exactContractRead{q: q, started: at, priceTickAt: at, bidAt: at, askAt: at}, contract, true)
}

// A book that holds a stock is measured: the stock's live quote, as the exact
// read builds it in an open session, is a price the evidence takes. The same
// quote on a frozen feed, or from a market that is closed, is none.
func TestOptionExitEvidenceTakesTheExactReadsStockQuote(t *testing.T) {
	complete := func(t *testing.T, f *optionEvidenceFixture, pos *rpc.PositionsResult, now time.Time) optionexit.Evidence {
		t.Helper()
		return collectOptionExitEvidence(context.Background(), f, pos, risk.DefaultRulebookPolicy(), now, func() time.Time { return now })
	}
	stock := func(pos *rpc.PositionsResult) rpc.ContractParams {
		c, _ := optionexit.ExactContract(pos.Stocks[0])
		return c
	}

	t.Run("live in an open session", func(t *testing.T) {
		f, pos, now := newOptionEvidenceFixture()
		f.price = exactStockSnapshot(stock(pos), now, rpc.MarketDataLive)
		if ev := complete(t, f, pos, now); ev.Failure != "" || ev.Fingerprint == "" {
			t.Fatalf("a live stock quote of an open session did not measure the book: %+v", ev)
		}
	})

	t.Run("frozen in an open session", func(t *testing.T) {
		f, pos, now := newOptionEvidenceFixture()
		f.price = exactStockSnapshot(stock(pos), now, rpc.MarketDataFrozen)
		if ev := complete(t, f, pos, now); ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" {
			t.Fatalf("a frozen stock quote measured the book: %+v", ev)
		}
	})

	// 16:30 UTC in August: the US options session is open, Xetra closed an
	// hour ago. The gateway can still call such a line live for a moment.
	xetraClosed := time.Date(2026, 8, 12, 16, 30, 0, 0, time.UTC)
	europeanBook := func() (*optionEvidenceFixture, *rpc.PositionsResult) {
		f, pos, _ := newOptionEvidenceFixture()
		// A held stock's row carries its listing venue as the exchange.
		pos.Stocks[0].Currency, pos.Stocks[0].Exchange = "EUR", "IBIS"
		c := stock(pos)
		f.scope.Positions[0].Contract = *previewIBKRContract(c)
		f.scope.Health.InitialCompletedAt, f.scope.Health.LastUpdateAt = xetraClosed, xetraClosed
		for _, model := range f.models {
			model.RequestedAt, model.ReceivedAt = xetraClosed, xetraClosed
		}
		fx, err := newCrossCurrencyOrderNotionalAuthority(1, "EUR", "USD", 1.1, xetraClosed, rpc.MarketDataLive)
		if err != nil {
			t.Fatal(err)
		}
		f.fxEvidence = fx
		return f, pos
	}

	t.Run("live from a closed market", func(t *testing.T) {
		f, pos := europeanBook()
		f.price = exactStockSnapshot(stock(pos), xetraClosed, rpc.MarketDataLive)
		if ev := complete(t, f, pos, xetraClosed); ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" {
			t.Fatalf("a stock quote from a closed market measured the book: %+v", ev)
		}
	})

	// A quote that says nothing about its session is checked against the
	// calendar, never taken as open.
	t.Run("no session named, market closed", func(t *testing.T) {
		f, pos := europeanBook()
		f.price = exactStockSnapshot(stock(pos), xetraClosed, rpc.MarketDataLive)
		f.price.SessionContext = nil
		if ev := complete(t, f, pos, xetraClosed); ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" {
			t.Fatalf("a stock quote with no session, from a closed market, measured the book: %+v", ev)
		}
	})

	// The same European book while Xetra trades measures, so the refusals
	// above are the closed market and nothing else in the fixture.
	t.Run("live from an open European market", func(t *testing.T) {
		f, pos := europeanBook()
		xetraOpen := time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC)
		f.scope.Health.InitialCompletedAt, f.scope.Health.LastUpdateAt = xetraOpen, xetraOpen
		for _, model := range f.models {
			model.RequestedAt, model.ReceivedAt = xetraOpen, xetraOpen
		}
		f.fxEvidence.EvidenceAt = xetraOpen
		f.price = exactStockSnapshot(stock(pos), xetraOpen, rpc.MarketDataLive)
		if ev := complete(t, f, pos, xetraOpen); ev.Failure != "" || ev.Fingerprint == "" {
			t.Fatalf("a live Xetra quote in its session did not measure the book: %+v", ev)
		}
	})
}

// The approval of an option exit judges the preview's own quote again. The live
// quote of an open session, as the exact read builds it, keeps the exit; one
// from outside the options session, or frozen, refuses it.
func TestOptionExitPreviewTakesTheExactReadsQuote(t *testing.T) {
	now := optionExitTestTime()
	row := optionExitTestRow()
	row.AvgCost = 1000
	pol := enabledOptionExitPolicy()
	rulebook := risk.DefaultRulebookPolicy()
	decision := evaluateOptionExit(pol.Buckets.TrailingStop.Options, row, now, true, true, true, rulebook.ExitActLossPct)
	exit, ok := optionexit.ExitRow(pol, rpc.ProtectionPolicyStatus{}, row, rpc.TradeProposalSourceFingerprints{}, now, decision, risk.IndexPutRoleDirectional, 0.05, rulebook)
	if !ok || exit.Bucket != rpc.TradeProposalBucketOptionLossExit {
		t.Fatalf("no loss exit to approve: %+v", exit)
	}
	for _, tc := range []struct {
		name string
		at   time.Time
		feed string
		want string
	}{
		{"live in an open session", now, rpc.MarketDataLive, ""},
		{"live after the options close", time.Date(2026, 8, 12, 21, 0, 0, 0, time.UTC), rpc.MarketDataLive, "option_exit_preview_policy_blocked"},
		{"frozen in an open session", now, rpc.MarketDataFrozen, "option_exit_preview_policy_blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := approvedOptionExitPreview(exit, now)
			preview.Position.AverageCost = row.AvgCost
			s := &Server{now: func() time.Time { return tc.at }}
			q := &rpc.Quote{Symbol: row.Symbol, Contract: exit.Contract, Bid: row.OptionBid, Ask: row.OptionAsk, DataType: tc.feed, AsOf: tc.at}
			preview.Quote = s.finishExactContractQuote(exactContractRead{q: q, started: tc.at, priceTickAt: tc.at, bidAt: tc.at, askAt: tc.at}, exit.Contract, false)
			got := optionExitPreviewDecisionBlockers(exit, preview)
			if tc.want == "" && len(got) != 0 || tc.want != "" && !hasTradingBlocker(got, tc.want) {
				t.Fatalf("blockers %+v, want %q", got, tc.want)
			}
		})
	}
}
