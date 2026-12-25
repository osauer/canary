// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"math"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReduceSweep100PercentDoesNotFullyCloseWithHedgePresent(t *testing.T) {
	hedgeDelta := -0.5
	hedgeUnderlying := 100.0
	pos := testBook(
		[]rpc.PositionView{
			{Symbol: "SYNTHB", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 1000, Mark: 50},
		},
		[]rpc.PositionView{

			{Symbol: "SPY", SecType: "OPTION", ConID: 2, Currency: "USD", Quantity: 2, Right: "P", Delta: &hedgeDelta, Underlying: &hedgeUnderlying, Multiplier: 100},
		},
	)
	cands, netDelta, _, target, blockers := NetSweep(pos, pos, 100, uncovered)
	if len(blockers) > 0 {
		t.Fatalf("unexpected blockers: %+v", blockers)
	}
	if !approxEqual(netDelta, 40000, 0.01) {
		t.Fatalf("netDelta=%v, want 40000", netDelta)
	}
	if !approxEqual(target, 40000, 0.01) {
		t.Fatalf("target=%v, want 40000 (100%% of net 40000)", target)
	}
	if _, ok := findCandidate(cands, 2); ok {
		t.Fatalf("the long put hedge must never be selected, at any percent including 100")
	}
	stock, ok := findCandidate(cands, 1)
	if !ok {
		t.Fatalf("SYNTHB should be a candidate")
	}
	if stock.Qty != 800 {
		t.Fatalf("SYNTHB qty=%d, want 800 — NOT the full 1000 held, because the hedge already absorbs part of net risk", stock.Qty)
	}
	if stock.Qty >= 1000 {
		t.Fatalf("100%% must not mean \"close everything eligible\" when a hedge offsets net exposure")
	}
}

func uncovered(rpc.PositionView) float64 { return 0 }

func TestReduceSweepRequiresCompleteExposure(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*rpc.PositionsResult)
	}{
		{"stale_short", func(p *rpc.PositionsResult) { p.Stocks[1].Stale = true }},
		{"missing_mark", func(p *rpc.PositionsResult) { p.Stocks[1].Mark = 0 }},
		{"missing_fx", func(p *rpc.PositionsResult) { p.Stocks[1].Currency = "EUR" }},
		{"invalid_mark", func(p *rpc.PositionsResult) { p.Stocks[1].Mark = math.NaN() }},
		{"invalid_fx", func(p *rpc.PositionsResult) {
			p.Stocks[1].Currency, p.Stocks[1].FXRate = "EUR", new(math.Inf(1))
		}},
		{"missing_delta", func(p *rpc.PositionsResult) {
			p.Stocks = p.Stocks[:1]
			p.Options = []rpc.PositionView{{Symbol: "HEDGE", ConID: 3, SecType: "OPTION", Currency: "USD", Quantity: 4, Right: "P", Multiplier: 100, Underlying: new(100.0)}}
		}},
		{"missing_authority", func(p *rpc.PositionsResult) { p.Authority = nil }},
		{"partial_download", func(p *rpc.PositionsResult) { p.Authority.Availability = rpc.AccountDataUnavailable }},
		{"stale_download", func(p *rpc.PositionsResult) { p.Authority.Freshness = rpc.AccountDataFreshnessStale }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pos := testBook([]rpc.PositionView{
				{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100},
				{Symbol: "SHORT", SecType: "STOCK", ConID: 2, Currency: "USD", Quantity: -200, Mark: 100},
			}, nil)
			tc.edit(pos)
			cands, net, complete, target, blockers := NetSweep(pos, pos, 50, uncovered)
			if complete || len(cands) != 0 || target != 0 || len(blockers) != 1 || blockers[0].Code != "net_delta_incomplete" {
				t.Fatalf("partial book authorized a sweep: complete=%v candidates=%d target=%v blockers=%+v", complete, len(cands), target, blockers)
			}
			if math.IsNaN(net) || math.IsInf(net, 0) {
				t.Fatal("unavailable net exposure must remain JSON-serializable")
			}
		})
	}
}

func TestReduceSweepCompleteHedgedBookReducesNetExposure(t *testing.T) {
	pos := testBook([]rpc.PositionView{
		{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100},
		{Symbol: "SHORT", SecType: "STOCK", ConID: 2, Currency: "USD", Quantity: -200, Mark: 100},
	}, nil)
	cands, net, complete, target, blockers := NetSweep(pos, pos, 50, uncovered)
	if net != -10000 || !complete || target != 5000 || len(blockers) != 0 {
		t.Fatalf("complete book blocked: net=%v complete=%v target=%v blockers=%+v", net, complete, target, blockers)
	}
	if len(cands) != 1 || cands[0].Row.ConID != 2 || cands[0].Qty != 50 {
		t.Fatalf("expected covering 50 short shares, got %+v", cands)
	}
}

func TestReduceNetSweepNeverSellsALockedHedge(t *testing.T) {
	pos := longsAndPuts()
	cands, net, _, _, _ := NetSweep(pos, pos, 50, uncovered)
	if _, ok := findCandidate(cands, 9); !ok || net >= 0 {
		t.Fatalf("precondition: the unlocked net sweep of a net-short book sells the puts; net=%v cands=%+v", net, cands)
	}
	locks := rpc.HoldingLocks{Locks: []rpc.HoldingLock{{ConID: 9, Symbol: "SPY", Role: rpc.HoldingLockRoleHedge}}}
	book, kept := UnlockedBook(pos, locks)
	if len(kept) != 1 || kept[0].ConID != 9 || kept[0].Reason != KeptLocked || kept[0].Role != rpc.HoldingLockRoleHedge {
		t.Fatalf("kept = %+v, want the locked puts disclosed", kept)
	}
	cands, net, _, _, _ = NetSweep(book, ExposureBook(pos, locks), 50, uncovered)
	if _, ok := findCandidate(cands, 9); ok {
		t.Fatal("a locked hedge was selected by the net sweep")
	}
	if net <= 0 {
		t.Fatalf("net of the unlocked book = %v, want long", net)
	}
	if _, ok := findCandidate(cands, 1); !ok {
		t.Fatalf("the unlocked book's longs are not trimmed: %+v", cands)
	}
	if len(pos.Options) != 1 {
		t.Fatal("taking locked lines out must not change the caller's positions")
	}
}

// A book of a locked core long, an unlocked long and unlocked long puts that
// protect the core. Read without the core, the book was net short, so the
// net sweep sold the puts and left the core unhedged. A locked core line
// counts toward the direction and size, though it is never traded.
func TestReduceNetSweepCountsALockedCoreLine(t *testing.T) {
	locks := rpc.HoldingLocks{Locks: []rpc.HoldingLock{{Symbol: "CORE", Role: rpc.HoldingLockRoleCore}}}
	// Core 30,000 + long 5,000 - puts 20,000 is net long 15,000: the long is
	// cut and the protection kept. Core 10,000 leaves the book net short
	// 5,000: the puts are trimmed by half of that (5 contracts), not by half
	// of the unlocked book's 15,000 (15).
	for _, c := range []struct {
		core, net  float64
		sells, qty int
	}{{300, 15000, 2, 50}, {100, -5000, 9, 5}} {
		pos := testBook([]rpc.PositionView{
			{Symbol: "CORE", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: c.core, Mark: 100},
			{Symbol: "LONG", SecType: "STOCK", ConID: 2, Currency: "USD", Quantity: 50, Mark: 100},
		}, []rpc.PositionView{
			{Symbol: "IDX", SecType: "OPTION", ConID: 9, Currency: "USD", Quantity: 40, Right: "P", Multiplier: 100, Delta: new(-0.05), Underlying: new(100.0)},
		})
		unlocked, _ := UnlockedBook(pos, locks)
		cands, net, _, target, blockers := NetSweep(unlocked, ExposureBook(pos, locks), 50, uncovered)
		if len(blockers) > 0 {
			t.Fatalf("core %v: blockers %+v", c.core, blockers)
		}
		if !approxEqual(net, c.net, 1e-6) || !approxEqual(target, math.Abs(c.net)/2, 1e-6) {
			t.Fatalf("core %v: net %v target %v, want net %v and half of it", c.core, net, target, c.net)
		}
		if len(cands) != 1 || cands[0].Row.ConID != c.sells || cands[0].Qty != c.qty {
			t.Fatalf("core %v: candidates %+v, want %d of contract %d only", c.core, cands, c.qty, c.sells)
		}
	}
}

func TestReduceLongsSweepCutsEachLongAndKeepsShorts(t *testing.T) {
	pos := longsAndPuts()
	cands, kept := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 25}, ScopeFacts{}, uncovered)
	long, ok := findCandidate(cands, 1)
	if !ok || long.Qty != 25 {
		t.Fatalf("LONG = %+v, want 25 of 100", long)
	}
	tech, ok := findCandidate(cands, 2)
	if !ok || tech.Qty != 1 {
		t.Fatalf("TECH = %+v, want floor(25%% of 7) = 1", tech)
	}
	if keptReason(kept, 3) != keptShort || keptReason(kept, 9) != keptShort {
		t.Fatalf("kept = %+v, want the short stock and the long puts kept as short-delta", kept)
	}
	all, _ := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 100}, ScopeFacts{}, uncovered)
	if c, _ := findCandidate(all, 2); c.Qty != 7 {
		t.Fatalf("100%% of TECH = %d, want the whole line", c.Qty)
	}
	small, _ := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 10}, ScopeFacts{}, uncovered)
	if c, _ := findCandidate(small, 2); blockerCode(c.Blockers) != "percent_too_small" {
		t.Fatalf("10%% of 7 = %+v, want percent_too_small disclosed, never forced up", c)
	}
}

func TestReduceAllSweepBuysBackShortsAndSellsUnlockedPuts(t *testing.T) {
	cands, kept := ScopedSweep(longsAndPuts(), rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeAll, Percent: 100}, ScopeFacts{}, uncovered)
	if len(kept) != 0 || len(cands) != 4 {
		t.Fatalf("all/100 = %d candidates, kept %+v; want every unlocked line", len(cands), kept)
	}
	if c, _ := findCandidate(cands, 3); c.Qty != 50 || c.Row.Quantity >= 0 {
		t.Fatalf("SHRT = %+v, want the whole short bought back", c)
	}
}

func TestReduceScopedSweepBySectorAndBeta(t *testing.T) {
	pos := longsAndPuts()
	facts := ScopeFacts{
		Betas:   map[string]float64{"LONG": 0.8, "TECH": 1.6, "SHRT": 2.1},
		Sectors: map[string]string{"LONG": "Financials", "TECH": "Information Technology", "SHRT": "Consumer Discretionary"},
	}
	bySector, kept := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 50, Sectors: []string{"information technology"}}, facts, uncovered)
	if len(bySector) != 1 || bySector[0].Row.ConID != 2 || bySector[0].sector != "Information Technology" || keptReason(kept, 1) != keptOutOfScope {
		t.Fatalf("sector sweep = %+v kept %+v, want TECH alone", bySector, kept)
	}
	byBeta, kept := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 50, MinBeta: 1.3}, facts, uncovered)
	if len(byBeta) != 1 || byBeta[0].Row.ConID != 2 || byBeta[0].beta == nil || *byBeta[0].beta != 1.6 || keptReason(kept, 1) != keptOutOfScope {
		t.Fatalf("beta sweep = %+v kept %+v, want TECH alone with its beta", byBeta, kept)
	}
	delete(facts.Betas, "TECH")
	unknown, _ := ScopedSweep(pos, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 50, MinBeta: 1.3}, facts, uncovered)
	if c, ok := findCandidate(unknown, 2); !ok || blockerCode(c.Blockers) != "beta_unavailable" {
		t.Fatalf("TECH without a beta = %+v, want beta_unavailable disclosed, never silently in or out", c)
	}
}

// A holding the broker reports as having no market (terminal non-reporting)
// at zero value carries no exposure: it no longer blocks the book's
// reduction, and the basket names it as left out (review finding). A zero
// mark without that verdict still blocks.
func TestReduceSweepCountsADefunctHoldingAsZero(t *testing.T) {
	defunct := rpc.PositionView{Symbol: "DEFQ", SecType: "STOCK", ConID: 9, Currency: "USD", Quantity: 20000, Stale: true,
		QuoteExpectation: rpc.QuoteExpectationNone, QuoteExpectationReason: rpc.QuoteExpectationReasonTerminal}
	pos := testBook([]rpc.PositionView{{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100}, defunct}, nil)
	cands, net, complete, _, blockers := NetSweep(pos, pos, 50, uncovered)
	if !complete || net != 10000 || len(blockers) != 0 {
		t.Fatalf("a defunct holding blocked the book: complete=%v net=%v blockers=%+v", complete, net, blockers)
	}
	var left bool
	for _, c := range cands {
		if c.Row.ConID == 9 {
			left = c.Qty == 0 && len(c.Blockers) == 1 && c.Blockers[0].Code == "defunct_holding"
		}
	}
	if !left {
		t.Fatalf("candidates %+v, want the defunct holding left out and named", cands)
	}
	defunct.QuoteExpectation = ""
	pos = testBook([]rpc.PositionView{{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100}, defunct}, nil)
	if _, _, complete, _, _ := NetSweep(pos, pos, 50, uncovered); complete {
		t.Fatal("a stale zero-mark holding without the broker's verdict counted as zero")
	}
}
