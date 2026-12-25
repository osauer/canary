// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/mandatecut"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	hedgeTrimCalls = 9911
	hedgeTrimNear  = 9921
	hedgeTrimFar   = 9922
)

// hedgeTrimBook is a EUR account holding USD lines at a rate of 0.5: SYNA
// calls worth long EUR of delta, beside 2 near and 20 far index puts, each
// contract short 5,000 EUR of delta, 110,000 EUR together.
func hedgeTrimBook(long float64) (*rpc.AccountResult, *rpc.PositionsResult) {
	hedge := risk.DefaultRulebookPolicy().HedgeSymbols[0]
	option := func(symbol string, conID int, right, expiry string, qty, delta, spot, mark float64) rpc.PositionView {
		mv := mark * 100 * qty
		return rpc.PositionView{Symbol: symbol, SecType: rpc.SecTypeOption, ConID: conID, Exchange: "SMART", Currency: "USD", FXRate: new(0.5),
			Quantity: qty, Multiplier: 100, Mark: mark, MarketValue: mv, MarketValueBase: new(mv * 0.5), AvgCost: mark * 100,
			Expiry: expiry, Strike: spot, Right: right, Delta: new(delta), Underlying: new(spot)}
	}
	calls := option("SYNA", hedgeTrimCalls, "C", "20270115", 10, long/100000, 200, 4)
	near := option(hedge, hedgeTrimNear, "P", "20261218", 2, -0.25, 400, 6)
	far := option(hedge, hedgeTrimFar, "P", "20270115", 20, -0.25, 400, 6)
	pos := &rpc.PositionsResult{
		AsOf: mandateTestNow,
		Authority: &rpc.AccountDataAuthority{Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent, PortfolioComplete: true,
			Scope: rpc.AccountDataScope{AccountID: deltaTestScope.Account, AccountMode: deltaTestScope.Mode}},
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Options:   []rpc.PositionView{calls, far, near},
		ByUnderlying: []rpc.PositionGroup{
			{Underlying: "SYNA", Options: []rpc.PositionView{calls}, GroupDollarDeltaBase: new(long), GroupMarketValueBase: calls.MarketValueBase},
			{Underlying: hedge, Options: []rpc.PositionView{far, near}, GroupDollarDeltaBase: new(-110000.0), GroupMarketValueBase: new(6600.0)},
		},
	}
	return &rpc.AccountResult{AccountID: deltaTestScope.Account, NetLiquidation: 200000, BaseCurrency: "EUR"}, pos
}

// Once the calls are sold the index puts stay, and can be worth more than
// what is left to protect. Past the over-hedge line Canary offers their sale
// back to the band top, for the owner's device only (a trim card for the
// owner's tap; the rules that a hedge-listed put is never sold and "flatten
// to hedges" still stand for every unattended sale).
func TestHedgeTrimOffersTheSaleBackToTheBandTop(t *testing.T) {
	engine := &proposalEngine{server: &Server{}}
	policy := policyfiles.DefaultProtection()
	policy.Buckets.RiskReduction.MaxOrderNotional = 1e9
	_, status := (*protectionPolicyManager)(nil).Active()
	trims := func(long float64, edit func(*rpc.PositionsResult)) []rpc.TradeProposal {
		acct, pos := hedgeTrimBook(long)
		if edit != nil {
			edit(pos)
		}
		return engine.hedgeTrimProposals(context.Background(), policy, status, acct, pos, rpc.TradeProposalSourceFingerprints{}, mandateTestNow)
	}

	// 110,000 EUR short against 50,000 EUR long is 220%. No regime was
	// observed, so the highest band applies: a 140% line and a 70% top.
	// 35,000 EUR stays: 15 contracts go, the nearer expiry first. Measured in
	// dollars the puts would read 440% and 18 would go.
	props := trims(50000, nil)
	if len(props) != 2 {
		t.Fatalf("an over-hedged book produced %d rows, want 2: %+v", len(props), props)
	}
	near, far := props[0], props[1]
	if near.Contract.ConID != hedgeTrimNear || near.Quantity != 2 || near.PositionEffect != rpc.OrderPositionEffectClose ||
		far.Contract.ConID != hedgeTrimFar || far.Quantity != 13 || far.PositionEffect != rpc.OrderPositionEffectReduce {
		t.Fatalf("rows: near %d of con %d (%s), far %d of con %d (%s)", near.Quantity, near.Contract.ConID, near.PositionEffect, far.Quantity, far.Contract.ConID, far.PositionEffect)
	}
	for _, p := range props {
		if p.Bucket != rpc.TradeProposalBucketRiskReduction || p.Action != rpc.OrderActionSell {
			t.Fatalf("row %+v: want a risk-reduction sale", p)
		}
		// The row is the owner's to send: no pre-authorised bucket carries it.
		if bucket := automaticBucketFor(p); bucket != "" {
			t.Fatalf("the trim maps to the pre-authorised bucket %q", bucket)
		}
		for _, want := range []string{"220% of the long book", "140% over-hedge line", "70% band top"} {
			if !strings.Contains(p.Reason, want) {
				t.Fatalf("reason %q does not say %q", p.Reason, want)
			}
		}
	}

	// A positions read that is not current, or not the whole portfolio, can
	// have lost its long lines; with none left there is nothing to compare
	// with. Neither offers a put.
	if props := trims(50000, func(pos *rpc.PositionsResult) { pos.Authority.Freshness = rpc.AccountDataFreshnessStale }); len(props) != 0 {
		t.Fatalf("a stale positions read trimmed the hedge: %+v", props)
	}
	if props := trims(50000, func(pos *rpc.PositionsResult) { pos.Authority.PortfolioComplete = false }); len(props) != 0 {
		t.Fatalf("a partial positions read trimmed the hedge: %+v", props)
	}
	if props := trims(50000, func(pos *rpc.PositionsResult) {
		pos.Options, pos.ByUnderlying = pos.Options[1:], pos.ByUnderlying[1:]
	}); len(props) != 0 {
		t.Fatalf("a book whose long lines are gone offered its puts: %+v", props)
	}
	// Inside the line nothing is offered, and an unmeasured book sells no
	// protection.
	if props := trims(100000, nil); len(props) != 0 {
		t.Fatalf("a hedge at 110%%, inside the 140%% line, was trimmed: %+v", props)
	}
	if props := trims(50000, func(pos *rpc.PositionsResult) { pos.ByUnderlying[0].GroupDollarDeltaBase = nil }); len(props) != 0 {
		t.Fatalf("a book with an unmeasured long line trimmed its hedge: %+v", props)
	}
	if props := trims(50000, func(pos *rpc.PositionsResult) {
		pos.Options[1].Delta, pos.ByUnderlying[1].Options[0].Delta = nil, nil
	}); len(props) != 0 {
		t.Fatalf("a put without its delta was trimmed: %+v", props)
	}
}

// The trim's orders are sized as a forced cut's are: by the money caps, and
// by the option contract cap unless the order gate would pass the sale as a
// delta-reducing exit, judged against the whole book because it sells
// protection.
func TestHedgeTrimRowsFollowTheOrderGate(t *testing.T) {
	pol := risk.DefaultRulebookPolicy()
	policy := policyfiles.DefaultProtection()
	_, status := (*protectionPolicyManager)(nil).Active()
	_, pos := hedgeTrimBook(50000)
	hedge := pol.HedgeSymbols[0]
	plan := risk.HedgeTrimPlan{RatioPct: 220, ActPct: 140, TopPct: 70, GrossLongBase: 50000, ShortBase: 110000, TargetBase: 35000,
		Lines: []risk.HedgeTrimLine{
			{Symbol: hedge, Leg: bookdelta.OptionDesc(pos.Options[2]), Held: 2, Sell: 2, ShortPerContractBase: 5000},
			{Symbol: hedge, Leg: bookdelta.OptionDesc(pos.Options[1]), Held: 20, Sell: 13, ShortPerContractBase: 5000},
		}}
	rows := func(sizing mandateReductionInput) []rpc.TradeProposal {
		return hedgeTrimRows(policy, status, rpc.TradeProposalSourceFingerprints{}, mandateTestNow, pos, pol, plan, sizing, "EUR")
	}
	// A contract is 600 USD, 300 EUR: a 3,000 EUR cap admits 10. The book is
	// 60,000 EUR short with its puts, so their sale lowers its delta and the
	// gate lifts the 5-contract cap.
	sizing := mandateReductionInput{MaxOrderNotional: 1e9, OrderCapBase: 3000, MaxOptionContracts: 5, Exits: &deltaExitPlan{pos: pos, pol: pol}}
	props := rows(sizing)
	if len(props) != 2 || props[0].Quantity != 2 || props[1].Quantity != 10 || !strings.Contains(strings.Join(props[1].Details, " "), "hold one order to 10") {
		t.Fatalf("rows the gate admits: %+v", props)
	}
	// Without the gate's measurement the contract cap stays.
	sizing.Exits = nil
	if props := rows(sizing); len(props) != 2 || props[0].Quantity != 2 || props[1].Quantity != 5 {
		t.Fatalf("rows without current positions: %+v", props)
	}
	// A book long with its puts: their sale raises its delta, so the gate
	// keeps the cap and so does the row.
	_, long := hedgeTrimBook(200000)
	sizing.Exits = &deltaExitPlan{pos: long, pol: pol}
	props = hedgeTrimRows(policy, status, rpc.TradeProposalSourceFingerprints{}, mandateTestNow, long, pol, plan, sizing, "EUR")
	if len(props) != 2 || props[1].Quantity != 5 {
		t.Fatalf("rows in a book long with its puts: %+v", props)
	}
}

// No sale of a hedge-listed put goes unattended, whatever bucket names it and
// whatever the owner pre-authorised.
func TestHedgeListedPutIsNeverAutomatic(t *testing.T) {
	rig := newAutomaticTestRig(t, `pre_authorised = ["budget_reduction", "trailing_stop"]`)
	rig.server.coreStore = rig.core
	engine := rig.engine
	hedge := engine.rulebookPolicy().HedgeSymbols[0]
	// A loss exit, the bucket through which a put measured as directional
	// could otherwise leave unattended once the owner lists it.
	sale := func(symbol, right string) rpc.TradeProposal {
		return rpc.TradeProposal{Bucket: rpc.TradeProposalBucketOptionLossExit, Symbol: symbol, Action: rpc.OrderActionSell, Quantity: 1,
			OptionExit: &rpc.TradeProposalOptionExit{Kind: risk.OptionExitActionLoss},
			Contract:   rpc.ContractParams{ConID: 9931, Symbol: symbol, SecType: "OPT", Right: right, Expiry: "20270115", Strike: 400, Multiplier: 100}}
	}
	if bucket := engine.automaticBucket(sale("SYNA", "P")); bucket != rpc.PreAuthorisedBucketOptionLossExit {
		t.Fatalf("a single-name put loss exit maps to %q, want the loss-exit bucket", bucket)
	}
	if bucket := engine.automaticBucket(sale(hedge, "C")); bucket != rpc.PreAuthorisedBucketOptionLossExit {
		t.Fatalf("an index call loss exit maps to %q, want the loss-exit bucket", bucket)
	}
	if bucket := engine.automaticBucket(sale(hedge, "P")); bucket != "" {
		t.Fatalf("an index put loss exit maps to the pre-authorised bucket %q", bucket)
	}
	// The budget governor may name a put measured as directional; that row
	// waits for the owner too.
	budget := sale(hedge, "P")
	budget.Bucket, budget.OptionExit = rpc.TradeProposalBucketBudgetReduction, nil
	if automaticBucketFor(budget) != rpc.PreAuthorisedBucketBudgetReduction || engine.automaticBucket(budget) != "" {
		t.Fatalf("an index put budget row maps to %q", engine.automaticBucket(budget))
	}
}

// Desk's controller sends reductions under its standing mandate. A put on a
// hedge-listed index is not among them: Canary refuses the item whatever
// class the grant names.
func TestDeskMandateNeverSellsAHedgeListedPut(t *testing.T) {
	server := &Server{}
	engine := &proposalEngine{server: server}
	hedge := engine.rulebookPolicy().HedgeSymbols[0]
	row := func(symbol string) rpc.TradeProposal {
		return rpc.TradeProposal{Key: "risk_reduction:synthetic", Revision: "rev-1", Bucket: rpc.TradeProposalBucketRiskReduction, Symbol: symbol,
			Action: rpc.OrderActionSell, Quantity: 2, OrderType: rpc.OrderTypeLMT,
			Contract: rpc.ContractParams{ConID: 9941, Symbol: symbol, SecType: "OPT", Right: "P", Expiry: "20270115", Strike: 400, Multiplier: 100}}
	}
	grant := &deskExecutionGrant{Key: "risk_reduction:synthetic", Revision: "rev-1", Class: rpc.DeskClassReduce}
	server.brokerWrites.deskExecutionGrant.Store(grant)
	blockers := engine.deskSubmitBlockers(row(hedge), grant, "")
	if len(blockers) != 1 || blockers[0].Code != deskBlockerProtectionOwnerOnly {
		t.Fatalf("an index put under the standing mandate: %+v, want %s", blockers, deskBlockerProtectionOwnerOnly)
	}
	for _, b := range engine.deskSubmitBlockers(row("SYNA"), grant, "") {
		if b.Code == deskBlockerProtectionOwnerOnly {
			t.Fatalf("a single-name put was refused as protection: %+v", b)
		}
	}
}

// The trim stays its own card beside an exit that sells more of the same put than the trim does. That exit is
// for the whole line and leads by size, so covering the trim would leave the
// owner one choice, selling every put, where the trim keeps the band's share.
func TestHedgeTrimIsNotCoveredByAnExitOfTheSamePut(t *testing.T) {
	hedge := risk.DefaultRulebookPolicy().HedgeSymbols[0]
	contract := rpc.ContractParams{ConID: hedgeTrimFar, Symbol: hedge, SecType: "OPT", Right: "P", Expiry: "20270115", Strike: 400, Multiplier: 100}
	exit := rpc.TradeProposal{Key: "option_loss_exit:synthetic", Bucket: rpc.TradeProposalBucketOptionLossExit, State: rpc.TradeProposalStateGenerated,
		Symbol: hedge, Action: rpc.OrderActionSell, Quantity: 20, OrderType: rpc.OrderTypeLMT, Contract: contract,
		OptionExit: &rpc.TradeProposalOptionExit{Kind: risk.OptionExitActionLoss}}
	trim := rpc.TradeProposal{Key: "risk_reduction:synthetic", Bucket: rpc.TradeProposalBucketRiskReduction, State: rpc.TradeProposalStateGenerated,
		Symbol: hedge, Action: rpc.OrderActionSell, Quantity: 13, OrderType: rpc.OrderTypeLMT, Contract: contract}
	issuer := trim
	issuer.Key, issuer.Issuer = "risk_reduction:issuer", "Synthetic Issuer"

	rows := []rpc.TradeProposal{exit, trim}
	mergeSameContractProposals(rows, nil)
	if rows[1].State != rpc.TradeProposalStateGenerated || rows[1].CoveredBy != "" || len(rows[1].Blockers) != 0 {
		t.Fatalf("the trim was covered by the exit: %+v", rows[1])
	}
	// An issuer trim of the same size on the same contract is still covered:
	// the exemption is the protection trim's alone.
	rows = []rpc.TradeProposal{exit, issuer}
	mergeSameContractProposals(rows, nil)
	if rows[1].CoveredBy != exit.Key {
		t.Fatalf("an issuer trim was not covered by the larger exit: %+v", rows[1])
	}
}

// The loss measure counts the contracts the trim names, on the plan the card
// is built from, and the forced reduction sizes its cuts without them.
func TestMandateCountsTheProtectionTheTrimNames(t *testing.T) {
	engine := &proposalEngine{server: &Server{}}
	acct, pos := hedgeTrimBook(50000)
	plan, pol, base, ok := engine.hedgeTrimPlan(context.Background(), acct, pos, mandateTestNow)
	if !ok || base != "EUR" {
		t.Fatalf("no plan for an over-hedged book: %+v", plan)
	}
	legs, _, _, _ := mandatebook.Legs(pos, "EUR", mandateTestNow)
	mandatebook.MarkProtection(legs, pol)
	mandateMarkProtectionExcess(legs, pos, pol, plan)
	excess := map[string]float64{}
	for _, l := range legs {
		if l.ProtectionExcess != 0 && !l.Protection {
			t.Fatalf("excess on a leg that is not protection: %+v", l)
		}
		excess[l.ID] = l.ProtectionExcess
	}
	if excess[mandatebook.LegID(pos.Options[2])] != 2 || excess[mandatebook.LegID(pos.Options[1])] != 13 || excess[mandatebook.LegID(pos.Options[0])] != 0 {
		t.Fatalf("excess by leg: %v, want both near puts, 13 far puts and no calls", excess)
	}
	sizing := mandatecut.WithoutShortHedges(mandate.Input{Legs: legs})
	for _, l := range sizing.Legs {
		if l.ProtectionExcess != 0 {
			t.Fatalf("the cuts are sized on outgrown protection: %+v", l)
		}
	}
	if legs[1].ProtectionExcess == 0 || legs[2].ProtectionExcess == 0 {
		t.Fatal("sizing changed the verdict's own legs")
	}
	// Inside the over-hedge line there is no plan and nothing is marked.
	acct, pos = hedgeTrimBook(100000)
	if _, _, _, ok := engine.hedgeTrimPlan(context.Background(), acct, pos, mandateTestNow); ok {
		t.Fatal("a plan inside the over-hedge line")
	}
}

// The verdict hands the trim the broker's rows and the card the analysis
// view, which leaves out a stock reviewed as cancelled. Its zero mark would
// make the raw book unmeasured; the Rulebook inputs drop the reviewed name
// (rulefacts.EconomicNames), so the measure and the card plan the same trim.
func TestHedgeTrimPlanLeavesOutAReviewedDeadStock(t *testing.T) {
	const deadConID = 900301
	base := mandateTestNow
	record := earnings.TerminalRecord{Contract: earnings.TerminalContract{ConID: deadConID, Symbol: "SYNTHDEAD", SecType: "STK"}, Classification: earnings.TerminalClassEquityCancelled,
		EffectiveDate: "2026-08-01", VerifiedAt: base.Add(-time.Hour), RevalidateAfter: base.Add(24 * time.Hour)}
	server := &Server{
		earningsState: earningsRuntime{
			earningsTerminal: earnings.NewTerminalStoreForTest(2, base, record),
		},
	}
	engine := &proposalEngine{server: server}
	acct, pos := hedgeTrimBook(50000)
	dead := rpc.PositionView{Symbol: "SYNTHDEAD", SecType: "STK", ConID: deadConID, Exchange: "SMART", Currency: "USD", FXRate: new(0.5), Quantity: 100, Mark: 0, MarketValue: 0, MarketValueBase: new(0.0)}
	pos.Stocks = append(pos.Stocks, dead)
	pos.ByUnderlying = append(pos.ByUnderlying, rpc.PositionGroup{Underlying: "SYNTHDEAD", Stock: &dead, GroupDollarDeltaBase: new(0.0), GroupMarketValueBase: new(0.0)})
	raw, _, _, rawOK := engine.hedgeTrimPlan(context.Background(), acct, pos, base)
	card, _, _, cardOK := engine.hedgeTrimPlan(context.Background(), acct, server.analysisPositions(pos, base), base)
	if !cardOK || !rawOK {
		t.Fatalf("plan on the broker rows ok=%v, on the analysis view ok=%v: the measure and the card disagree", rawOK, cardOK)
	}
	if len(raw.Lines) != len(card.Lines) {
		t.Fatalf("the measure plans %d lines and the card %d", len(raw.Lines), len(card.Lines))
	}
	for i := range raw.Lines {
		if raw.Lines[i].Sell != card.Lines[i].Sell {
			t.Fatalf("line %d: the measure counts %v and the card sells %v", i, raw.Lines[i].Sell, card.Lines[i].Sell)
		}
	}
}

// Count them, fail closed: with no long book left the puts protect nothing
// and count whole, and a put the trim cannot measure makes the verdict
// unknown. Before, both read as no plan and the puts stayed out, so the
// verdict could read within while they alone could lose more than the loss
// room.
func TestMandateCountsPutsThatProtectNothingAndRefusesUnmeasuredOnes(t *testing.T) {
	engine := &proposalEngine{server: &Server{}}
	legsFor := func(pos *rpc.PositionsResult, pol risk.RulebookPolicy) []mandate.Leg {
		legs, _, _, _ := mandatebook.Legs(pos, "EUR", mandateTestNow)
		mandatebook.MarkProtection(legs, pol)
		return legs
	}

	acct, pos := hedgeTrimBook(0)
	pos.Options = pos.Options[1:] // the calls are sold
	pos.ByUnderlying = pos.ByUnderlying[1:]
	a, pol, _ := engine.hedgeTrimAssessment(context.Background(), acct, pos, mandateTestNow)
	if a.State != risk.HedgeTrimNoLongBook {
		t.Fatalf("puts with no long book assess as %s (%s)", a.State, a.Reason)
	}
	legs := legsFor(pos, pol)
	if why := mandateApplyHedgeTrim(legs, pos, a, pol); why != "" {
		t.Fatalf("a measured book got a reason: %s", why)
	}
	m, _ := mandate.MeasureLoss(mandate.Input{Legs: legs, Capital: mandate.Capital{Known: true}})
	if m == nil || m.ProtectionBase != 0 || m.ProtectionExcessBase <= 0 || m.PremiumBase != m.ProtectionExcessBase {
		t.Fatalf("puts that protect nothing are not counted whole: %+v", m)
	}

	acct, pos = hedgeTrimBook(50000)
	pos.Options[1].Delta = nil
	pos.ByUnderlying[1].Options[0].Delta = nil
	a, pol, _ = engine.hedgeTrimAssessment(context.Background(), acct, pos, mandateTestNow)
	if a.State != risk.HedgeTrimPutUnmeasured {
		t.Fatalf("a put without delta assesses as %s", a.State)
	}
	if why := mandateApplyHedgeTrim(legsFor(pos, pol), pos, a, pol); !strings.Contains(why, "index protection cannot be measured") {
		t.Fatalf("an unmeasured put gives no reason, so the verdict would stay known: %q", why)
	}

	// Inside the over-hedge line nothing changes.
	acct, pos = hedgeTrimBook(100000)
	a, pol, _ = engine.hedgeTrimAssessment(context.Background(), acct, pos, mandateTestNow)
	legs = legsFor(pos, pol)
	if why := mandateApplyHedgeTrim(legs, pos, a, pol); why != "" || a.State != risk.HedgeTrimInside {
		t.Fatalf("inside the line: state %s, reason %q", a.State, why)
	}
	for _, l := range legs {
		if l.ProtectionExcess != 0 {
			t.Fatalf("inside the line a leg counts: %+v", l)
		}
	}
}
