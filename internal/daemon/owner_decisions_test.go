// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/premiumbudget"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestAlertEpisodeRegistryIdleHeartbeatAndDuplicateSkipSQLiteWrites(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := corestore.Open(ctx, corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatalf("open corestore: %v", err)
	}
	defer func() { _ = store.Close() }()

	reg, err := alertshadow.NewEpisodeRegistry(ctx, store)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t0 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	evalAt := func(at time.Time, active bool) alertshadow.EpisodeEvaluation {
		if active {
			return alertRegistryEvaluation(at, alertRegistryCompleteCoverage(at), alertRegistryObservation(t, "idle-cadence", at, true))
		}
		return alertRegistryEvaluation(at, alertRegistryCompleteCoverage(at))
	}
	scope := evalAt(t0, false).AuthorityScope

	// First evaluation must persist to SQLite (revision 1).
	if _, err := reg.Apply(ctx, evalAt(t0, false)); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	doc1, ok, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
	if err != nil || !ok || doc1.Revision != 1 {
		t.Fatalf("after first apply: rev=%d ok=%v err=%v", doc1.Revision, ok, err)
	}

	// Duplicate input must update in-memory metrics without touching SQLite.
	if err := reg.RecordInputDisposition(ctx, scope, t0.Add(15*time.Second), []rpc.AlertSource{rpc.AlertSourceStress}, alertshadow.DispositionDuplicate); err != nil {
		t.Fatalf("RecordInputDisposition duplicate: %v", err)
	}
	docDup, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
	if err != nil || docDup.Revision != 1 {
		t.Fatalf("duplicate disposition wrote SQLite: rev=%d want 1 (err=%v)", docDup.Revision, err)
	}

	// Unchanged idle heartbeat within alertshadow.EpisodeIdlePersistInterval must stay in memory.
	if _, err := reg.Apply(ctx, evalAt(t0.Add(30*time.Second), false)); err != nil {
		t.Fatalf("idle Apply: %v", err)
	}
	docIdle, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
	if err != nil || docIdle.Revision != 1 {
		t.Fatalf("idle heartbeat wrote SQLite: rev=%d want 1 (err=%v)", docIdle.Revision, err)
	}

	// Opening an episode must persist immediately (revision 2).
	if _, err := reg.Apply(ctx, evalAt(t0.Add(45*time.Second), true)); err != nil {
		t.Fatalf("transition Apply: %v", err)
	}
	docOpen, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
	if err != nil || docOpen.Revision != 2 {
		t.Fatalf("episode transition did not persist immediately: rev=%d want 2 (err=%v)", docOpen.Revision, err)
	}

	// Idle heartbeat after alertshadow.EpisodeIdlePersistInterval flushes to SQLite (revision 3).
	if _, err := reg.Apply(ctx, evalAt(t0.Add(45*time.Second+alertshadow.EpisodeIdlePersistInterval), true)); err != nil {
		t.Fatalf("heartbeat flush Apply: %v", err)
	}
	docFlush, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
	if err != nil || docFlush.Revision != 3 {
		t.Fatalf("heartbeat interval did not flush: rev=%d want 3 (err=%v)", docFlush.Revision, err)
	}
}

func TestBudgetRulebookNetsDebitSpreadsAndCountsProtectionInTotal(t *testing.T) {
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
	policy.Buckets.BudgetReduction.Basis = rpc.BudgetBasisRulebook
	pol := risk.DefaultRulebookPolicy()

	// Construct a call debit spread on SPRD (long 100C paid 10,000, short 110C received 4,000 => netted at-risk 6,000)
	// plus an unrelated long call UNRL (paid 8,000) and a protection put SPY (paid 6,000 covering 100k stock).
	longSpread := budgetOptionLeg("SPRD", 801, "C", 1, 10000, 0)
	longSpread.Strike, longSpread.Expiry, longSpread.TradingClass, longSpread.Currency, longSpread.FXRate, longSpread.AvgCost = 100, "20260918", "SPRD", "EUR", new(1.0), 10000
	shortSpread := budgetOptionLeg("SPRD", 802, "C", -1, -4000, 0)
	shortSpread.Strike, shortSpread.Expiry, shortSpread.TradingClass, shortSpread.Currency, shortSpread.FXRate, shortSpread.AvgCost = 110, "20260918", "SPRD", "EUR", new(1.0), 4000
	shortSpread.MarketValueBase = new(-4000.0)
	unrl := budgetOptionLeg("UNRL", 803, "C", 2, 4000, -1000)
	unrl.Strike, unrl.Expiry, unrl.Currency, unrl.FXRate, unrl.AvgCost = 50, "20260918", "EUR", new(1.0), 4000
	spyPut := budgetOptionLeg("SPY", 804, "P", 3, 2000, 0)
	spyPut.Strike, spyPut.Expiry, spyPut.Currency, spyPut.FXRate, spyPut.Delta, spyPut.Underlying, spyPut.AvgCost = 500, "20260918", "EUR", new(1.0), new(-0.5), new(100.0), 2000
	stock := rpc.PositionView{Symbol: "CORE", ConID: 805, SecType: "STK", Currency: "EUR", Quantity: 1000, Multiplier: 1, Mark: 100, MarketValue: 100000, MarketValueBase: new(100000.0), FXRate: new(1.0)}

	pos := &rpc.PositionsResult{
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Stocks:    []rpc.PositionView{stock},
		Options:   []rpc.PositionView{longSpread, shortSpread, unrl, spyPut},
	}
	// Netted total: SPRD 6,000 + UNRL 8,000 + SPY protection 6,000 = 20,000.
	// On NLV = 50,000: 20,000 / 50,000 = 40% >= 35% act (whereas without protection it would be 28% < 35%).
	// And SPRD netted is 6,000 (12% > 10%), NOT un-netted 10,000 (20%).
	input := premiumbudget.Input{Rulebook: pol, RulebookStatus: reviewedRulebookStatus(), NLVBase: new(50000.0), AccountBaseCurrency: "EUR"}
	rows, st := (&proposalEngine{}).budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, input, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
	if st == nil || st.MeasuredPremiumBase == nil || math.Abs(*st.MeasuredPremiumBase-20000) > 1e-6 {
		t.Fatalf("expected netted+protection total 20000, got %+v", st)
	}
	if st.State != rpc.BudgetStateOverBudget || st.ProtectionLegs != 1 {
		t.Fatalf("expected over_budget with 1 protection leg, got %+v", st)
	}
	for _, r := range rows {
		if r.Contract.ConID == 804 {
			t.Fatal("protection put must never be sold by the budget governor")
		}
	}
}

func TestOvernightMixedMarkPolicyFreezesPeaksAndBlocksSizingWhileBrakeStaysLive(t *testing.T) {
	// 1) Change 14: ratcheting peak & mandate HWM freeze while US options are closed,
	//    but the drawdown brake latch still triggers on an overnight drop.
	st := newTestRiskCapitalStore(t)
	c := testMandateConstitution()
	scope := testLiveObserveScope
	openTime := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC) // 11:00 ET (US options open)
	nightTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC) // 23:00 ET (US options closed)
	st.SetNow(func() time.Time { return openTime })
	reconcileNow(t, st)

	// Seed during open options session at 300,000.
	st.ObserveWithValuationAndSession(300000, riskcapital.MandatePnLReading{}, openTime, c, scope, false, nil, true)
	// Confirm a second open reading at 300,000.
	openTime2 := openTime.Add(10 * time.Minute)
	st.SetNow(func() time.Time { return openTime2 })
	st.ObserveWithValuationAndSession(300000, riskcapital.MandatePnLReading{}, openTime2, c, scope, false, nil, true)

	// Overnight stock rally to 320,000 while options are closed must NOT advance peak or mandate HWM.
	st.SetNow(func() time.Time { return nightTime })
	st.ObserveWithValuationAndSession(320000, riskcapital.MandatePnLReading{}, nightTime, c, scope, false, nil, false)
	nightTime2 := nightTime.Add(10 * time.Minute)
	st.SetNow(func() time.Time { return nightTime2 })
	st.ObserveWithValuationAndSession(320000, riskcapital.MandatePnLReading{}, nightTime2, c, scope, false, nil, false)
	st.LockForTest()
	peakAfterNight := st.StateForTest().AdjustedPeakBase
	hwmAfterNight := st.StateForTest().Mandate.HWMAdjustedEquity
	st.UnlockForTest()
	if peakAfterNight != 300000 || hwmAfterNight != 300000 {
		t.Fatalf("overnight reading ratcheted peaks: peak=%.2f hwm=%.2f, want 300000/300000", peakAfterNight, hwmAfterNight)
	}

	// Overnight drop to 150,000 (-50% >= 30% block) MUST still latch the drawdown brake 24/7.
	nightTime3 := nightTime.Add(20 * time.Minute)
	st.SetNow(func() time.Time { return nightTime3 })
	st.ObserveWithValuationAndSession(150000, riskcapital.MandatePnLReading{}, nightTime3, c, scope, false, nil, false)
	st.LockForTest()
	latched := st.StateForTest().BlockLatched
	st.UnlockForTest()
	if !latched {
		t.Fatal("expected drawdown brake to latch overnight on real drawdown")
	}

	// 2) Change 15a: budget governor attaches fresh_option_quote_required outside US options session.
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
	policy.Buckets.BudgetReduction.Basis = rpc.BudgetBasisRulebook
	pos := budgetTestBook()
	input := premiumbudget.Input{Rulebook: risk.DefaultRulebookPolicy(), RulebookStatus: reviewedRulebookStatus(), NLVBase: new(100000.0), AccountBaseCurrency: "EUR"}
	rows, _ := (&proposalEngine{}).budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, input, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, nightTime)
	if len(rows) == 0 {
		t.Fatal("expected advisory budget rows outside options session")
	}
	for _, r := range rows {
		if !slices.ContainsFunc(r.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "fresh_option_quote_required" }) {
			t.Fatalf("expected fresh_option_quote_required blocker on closed-session budget row %s, got %+v", r.Symbol, r.Blockers)
		}
	}

	// 3) Change 15b: stock trailing stop is blocked from seeding on a 23/5 overnight stock quote.
	stockRow := rpc.PositionView{
		Symbol: "AAPL", ConID: 265598, SecType: "STK", Currency: "USD",
		Quantity: 100, Mark: 200, Bid: new(199.5), Ask: new(200.5), MarketValue: 20000,
		TradePhase: string(marketcal.PhaseOvernight),
	}
	p, ok := trailingStopStockProposal(policy, rpc.ProtectionPolicyStatus{}, stockRow, rpc.TradeProposalSourceFingerprints{}, nightTime, true, 0.01, 0)
	if !ok {
		t.Fatal("expected blocked stock trailing stop proposal row")
	}
	if !slices.ContainsFunc(p.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "overnight_stock_quote" }) {
		t.Fatalf("expected overnight_stock_quote blocker, got %+v", p.Blockers)
	}

	// 4) Change 16: the gamma compute's closed-session spot reads Canary's retained prior session price.
	srv := &Server{
		marketCaches: marketCacheRuntime{
			prevCloses: quotes.NewPrevCloseCache(),
		},
	}
	srv.marketCaches.prevCloses.Put("SPY", quotes.PrevClose{Value: 585.25}, nightTime)
	if got := srv.gammaDeps().PrevClose("SPY", nightTime); got != 585.25 {
		t.Fatalf("retained previous close = %.2f, want 585.25", got)
	}
}
