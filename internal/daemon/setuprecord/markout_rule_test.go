// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func markoutTarget(t *testing.T, side string, qty float64) rpc.SetupMarkoutTarget {
	t.Helper()
	return rpc.SetupMarkoutTarget{
		OrderRef: "ref-1", ExecID: "exec-1", Horizon: rpc.SetupMarkoutHorizonT30, Status: rpc.SetupMarkoutPending,
		Contract: rpc.ContractParams{ConID: 9001, Symbol: "SYNX", SecType: "STK", Currency: "USD", Multiplier: 1},
		Side:     side, FillQuantity: qty, FillPrice: 10, TargetAt: markoutET(t, "2026-10-01 10:30"),
	}
}

func markoutQuote(t *testing.T, bid, ask, bidSize, askSize float64, age time.Duration) MarkoutQuote {
	t.Helper()
	return MarkoutQuote{Bid: new(bid), Ask: new(ask), BidSize: new(bidSize), AskSize: new(askSize),
		AsOf: markoutET(t, "2026-10-01 10:30").Add(-age), DataType: rpc.MarketDataLive}
}

func TestSetupMarkoutRuleMarksLongsAtTheBidAndShortsAtTheAsk(t *testing.T) {
	t.Parallel()
	now := markoutET(t, "2026-10-01 10:30")
	long := ResolveMarkout(markoutTarget(t, rpc.OrderActionBuy, 100), markoutQuote(t, 10.40, 10.45, 300, 100, 3*time.Second), now)
	if long.Status != rpc.SetupMarkoutCaptured || *long.MarkPrice != 10.40 || *long.Markout != 40 || *long.BidSize != 300 {
		t.Fatalf("long capture = %+v", long)
	}
	short := ResolveMarkout(markoutTarget(t, rpc.OrderActionSell, 100), markoutQuote(t, 10.40, 10.45, 50, 100, 3*time.Second), now)
	if short.Status != rpc.SetupMarkoutCaptured || *short.MarkPrice != 10.45 || *short.Markout != -45 {
		t.Fatalf("short capture = %+v", short)
	}
	call := markoutTarget(t, rpc.OrderActionBuy, 2)
	call.Contract = rpc.ContractParams{ConID: 9101, Symbol: "SYNX", SecType: "OPT", Currency: "USD", Expiry: "20261120", Strike: 25, Right: "C", Multiplier: 100}
	call.FillPrice = 1.20
	got := ResolveMarkout(call, markoutQuote(t, 1.10, 1.25, 2, 40, 0), now)
	if got.Status != rpc.SetupMarkoutCaptured || *got.Markout != -20 || got.Contract.Right != "C" || got.Contract.SecType != "OPT" {
		t.Fatalf("long call capture = %+v", got)
	}
	if got.Commission != nil {
		t.Fatal("markout invented a commission")
	}
}

func TestSetupMarkoutRuleRecordsTheFailingConditionWithoutPrices(t *testing.T) {
	t.Parallel()
	now := markoutET(t, "2026-10-01 10:30")
	for reason, mutate := range map[string]func(*rpc.SetupMarkoutTarget, *MarkoutQuote){
		"quote_not_two_sided":         func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.Ask = nil },
		"quote_not_positive_finite":   func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.Bid = new(-1.0) },
		"quote_crossed":               func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.Bid = new(10.50) },
		"quote_not_live":              func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.DataType = rpc.MarketDataDelayed },
		"quote_time_unavailable":      func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.AsOf = time.Time{} },
		"quote_after_target":          func(t *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.AsOf = t.TargetAt.Add(time.Millisecond) },
		"quote_too_old":               func(t *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.AsOf = t.TargetAt.Add(-61 * time.Second) },
		"displayed_size_unavailable":  func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.BidSize = nil },
		"displayed_size_insufficient": func(_ *rpc.SetupMarkoutTarget, q *MarkoutQuote) { q.BidSize = new(99.0) },
	} {
		target, quote := markoutTarget(t, rpc.OrderActionBuy, 100), markoutQuote(t, 10.40, 10.45, 300, 100, time.Second)
		mutate(&target, &quote)
		got := ResolveMarkout(target, quote, now)
		if got.Status != rpc.SetupMarkoutMissing || got.Reason != reason {
			t.Fatalf("%s: status=%s reason=%s", reason, got.Status, got.Reason)
		}
		if got.Bid != nil || got.Ask != nil || got.BidSize != nil || got.AskSize != nil || got.MarkPrice != nil || got.Markout != nil {
			t.Fatalf("%s: missing target carried prices: %+v", reason, got)
		}
	}
	// Exactly sixty seconds old and a locked market are still valid.
	got := ResolveMarkout(markoutTarget(t, rpc.OrderActionBuy, 100), markoutQuote(t, 10.40, 10.40, 100, 100, 60*time.Second), now)
	if got.Status != rpc.SetupMarkoutCaptured {
		t.Fatalf("boundary quote = %+v", got)
	}
}
