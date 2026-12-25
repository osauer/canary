// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// cashSweepTestNow is a Wednesday, so the settlement window and the next
// business day are one calendar day either side.
func cashSweepTestNow() time.Time { return time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC) }

// cashSweepTestPolicy enables the sweep with a cap far above any fixture's
// free cash unless a test sets one.
func cashSweepTestPolicy(mode string, maxOrderNotional float64) policyfiles.Protection {
	p := policyfiles.DefaultProtection()
	p.PolicyVersion = 9
	// Every sizing number is written: no reserve, no base minimum, no NLV
	// share and no order grid, so the band is keep_cash 5000 and min_tranche
	// 1000 alone.
	p.Cash.Sweep = &policyfiles.CashSweep{Enabled: true, Mode: mode, MaxOrderNotional: maxOrderNotional, Currency: map[string]policyfiles.SweepCurrency{},
		MinOrderNotional: new(0.0), MaxOrderPctNLV: new(0.0), ReserveFloorBase: new(0.0), ReservePctNLV: new(0.0), OrderStepBase: new(0.0), NoBuyWhileBorrowed: new(true)}
	for _, ccy := range []string{"USD", "EUR"} {
		c := policyfiles.DefaultSweepCurrency(ccy)
		c.KeepCash, c.MinTranche = new(5000.0), new(1000.0)
		c.SettlementDays = new(1)
		c.SettlementExchange = "SMART"
		c.SettlementValidThrough = "2027-12-31"
		p.Cash.Sweep.Currency[ccy] = c
	}
	return p
}

// cashSweepTestInput is a clean book in base EUR: the given trade-date cash
// per currency (USD at 0.9 EUR), a settled window, no commitments, no
// holdings.
func cashSweepTestInput(cash map[string]float64) cashplan.Input {
	in := cashplan.Input{
		BaseCurrency: "EUR",
		Ledger:       map[string]cashplan.LedgerRow{},
		Settlement:   cashplan.Settlement{Known: true, Unknown: map[string]string{}, SaleProceeds: map[string]float64{}, PurchaseCosts: map[string]float64{}, EquivalentSales: map[string]float64{}},
		Commitments:  cashplan.Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}},
		Holdings:     map[string][]cashplan.Holding{},
		Unclassified: map[string]string{},
	}
	for ccy, v := range cash {
		rate := 1.0
		if ccy == "USD" {
			rate = 0.9
		}
		in.Ledger[ccy] = cashplan.LedgerRow{Observed: true, TradeDate: v, ExchangeRate: rate}
	}
	return in
}

// cashSweepTestBill is a held vocabulary bill: face value in units of 1,000
// at 99% of face, maturing days after cashSweepTestNow.
func cashSweepTestBill(conID int, ccy, instrument string, units float64, days int) cashplan.Holding {
	mv := units * 1000 * 0.99
	return cashplan.Holding{
		Row:        rpc.PositionView{Symbol: "BBB", SecType: "BOND", ConID: conID, Currency: ccy, Quantity: units, MarketValue: mv},
		Instrument: instrument, Maturity: marketcal.UTCDay(cashSweepTestNow()).AddDate(0, 0, days), FaceValue: units * 1000, MarketValue: mv,
	}
}

func cashSweepCurrencyOf(t *testing.T, plan cashplan.Plan, ccy string) cashplan.CurrencyPlan {
	t.Helper()
	for _, cp := range plan.Currencies {
		if cp.Status.Currency == ccy {
			return cp
		}
	}
	t.Fatalf("no %s in plan %+v", ccy, plan.Status)
	return cashplan.CurrencyPlan{}
}

// Working buy orders from every client commit cash at their price bound;
// an armed, held or sending queued buy commits its worst price; a prepared,
// unarmed queue entry is never a commitment. A buy with no price bound makes
// its currency unknown. Principal diagnostics survive, but absent commission
// bounds and currency also prevent certifying the total commitments.
func TestCashSweepCommitmentsFromOrdersAndQueue(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	orders := []ibkrlib.OrderLifecycleEvent{
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Action: "BUY", OrderType: "LMT", SecType: "STK", Currency: "USD", TotalQuantity: 10, Remaining: 10, LimitPrice: 50, Account: "DU1234567"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Action: "BUY", OrderType: "LMT", SecType: "OPT", Currency: "USD", TotalQuantity: 2, Remaining: 2, LimitPrice: 1.5, Multiplier: 100, Account: "DU1234567"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Action: "SELL", SecType: "STK", Currency: "USD", TotalQuantity: 10, Remaining: 10, LimitPrice: 99, Account: "DU1234567"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Action: "BUY", SecType: "STK", Currency: "USD", TotalQuantity: 10, Remaining: 10, LimitPrice: 99, Account: "DU7654321"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Filled", Action: "BUY", SecType: "STK", Currency: "USD", TotalQuantity: 10, Filled: 10, LimitPrice: 99, Account: "DU1234567"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Action: "BUY", SecType: "STK", Currency: "EUR", TotalQuantity: 5, Remaining: 5, OrderType: "MKT", Account: "DU1234567"},
	}
	queued := func(state string) queuedAuthRecord {
		return queuedAuthRecord{State: state, Terms: rpc.QueuedAuthTerms{AccountID: "DU1234567", AccountMode: "paper", Action: "BUY", MaxQuantity: 3, WorstPrice: 20, Currency: "USD",
			Contract: rpc.ContractParams{SecType: "STK", Currency: "USD"}}}
	}
	got := cashplan.CommitmentsFrom(orders, queuedBuys([]queuedAuthRecord{queued(rpc.QueuedAuthPrepared), queued(rpc.QueuedAuthArmed), queued(rpc.QueuedAuthFilled)}, scope), scope)
	if !got.Known || got.ByCurrency["USD"] != 10*50+2*1.5*100+3*20 {
		t.Fatalf("USD committed = %v (%+v)", got.ByCurrency["USD"], got)
	}
	if got.Unknown["EUR"] == "" || !strings.Contains(got.Unknown["USD"], "commission") || got.Unknown[""] == "" {
		t.Fatalf("unknown = %+v", got.Unknown)
	}
	// Without the prepared record's arm nothing of it counts.
	if only := cashplan.CommitmentsFrom(nil, queuedBuys([]queuedAuthRecord{queued(rpc.QueuedAuthPrepared)}, scope), scope); only.ByCurrency["USD"] != 0 {
		t.Fatalf("an unauthorised queue entry committed %v", only.ByCurrency["USD"])
	}
	// An unknown fee currency also holds the sibling currency; the retained
	// principal is a diagnostic, not proof of fee-inclusive free cash.
	in := cashSweepTestInput(map[string]float64{"USD": 60000, "EUR": 60000})
	in.Commitments = got
	plan := cashplan.PlanFor(cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9), in, cashSweepTestNow())
	if s := cashSweepCurrencyOf(t, plan, "EUR").Status.State; s != rpc.CashSweepStateSettlementUnknown {
		t.Fatalf("EUR = %s", s)
	}
	if s := cashSweepCurrencyOf(t, plan, "USD").Status.State; s != rpc.CashSweepStateSettlementUnknown {
		t.Fatalf("USD = %s", s)
	}
}

// A redemption sells the nearest maturity (the ETF last) in whole units
// covering the gap, a full close when that takes everything, and is skipped
// while a held bill pays out before a sale today would settle.
func TestCashSweepRedeemNearestMaturity(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := cashSweepTestInput(map[string]float64{"USD": 3500})
	etf := cashplan.Holding{Row: rpc.PositionView{Symbol: "BBB", SecType: "STOCK", ConID: 900, Currency: "USD", Quantity: 100, MarketValue: 5000}, Instrument: "etf", MarketValue: 5000}
	in.Holdings["USD"] = []cashplan.Holding{etf, cashSweepTestBill(802, "USD", "us_tbill", 10, 80), cashSweepTestBill(801, "USD", "us_tbill", 2, 20)}
	plan := cashplan.PlanFor(policy, in, now)
	cp := cashSweepCurrencyOf(t, plan, "USD")
	// Gap 1,500; the 20-day bill is worth 990 a unit: sell both (a close).
	if cp.Side != rpc.CashSweepSideRedeem || cp.Holding.Row.ConID != 801 || cp.Quantity != 2 || math.Abs(cp.Gap-1500) > 1e-9 {
		t.Fatalf("redeem = %s conid %d qty %d gap %v", cp.Side, cp.Holding.Row.ConID, cp.Quantity, cp.Gap)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp)
	if row.Action != rpc.OrderActionSell || row.PositionEffect != rpc.OrderPositionEffectClose || row.SecType != "BOND" || row.Contract.ConID != 801 ||
		row.CashSweep.MaturityDate != "2026-10-20" || row.CashSweep.QuantityUnit != rpc.CashSweepQuantityPosition || row.MaxQuantity != 2 {
		t.Fatalf("redeem row = %+v / %+v", row, row.CashSweep)
	}
	// Only the ETF: a partial reduce.
	in.Holdings["USD"] = []cashplan.Holding{etf}
	cp = cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD")
	if cp.Holding.Instrument != "etf" || cp.Quantity != 30 {
		t.Fatalf("ETF redeem = %+v qty %d", cp.Holding, cp.Quantity)
	}
	// A bill paying out tomorrow (the next business day) makes the sale
	// pointless.
	in.Holdings["USD"] = []cashplan.Holding{etf, cashSweepTestBill(803, "USD", "us_tbill", 5, 1)}
	cp = cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD")
	if cp.Status.State != rpc.CashSweepStateHold || !strings.Contains(cp.Status.Reason, "pays out on 2026-10-01") {
		t.Fatalf("pays out first = %+v", cp.Status)
	}
}

// A resolved row is an ordinary proposal: active rows carry no blocker and
// are automatically eligible, shadow rows carry only shadow_mode, and every
// row waits the full veto window. The tax review is advisory: without it a
// row carries a detail line and no blocker, and the status says tax_reviewed
// false.
func TestCashSweepResolvedRowsAreOrdinaryProposals(t *testing.T) {
	now := cashSweepTestNow()
	for _, tc := range []struct {
		mode     string
		reviewed bool
		codes    []string
	}{
		{rpc.CashSweepModeShadow, false, []string{"shadow_mode"}},
		{rpc.CashSweepModeActive, false, nil},
		{rpc.CashSweepModeActive, true, nil},
	} {
		policy := cashSweepTestPolicy(tc.mode, 1e9)
		if tc.reviewed {
			policy.Cash.Sweep.TaxReviewedAt = "2026-09-30"
		}
		setSweepCcy(policy.Cash.Sweep, "EUR", func(c *policyfiles.SweepCurrency) { c.ISINs = []string{synthDEBill} })
		src := usBillSource(now)
		src.byID[synthDEBill] = []ibkrlib.BondContractDetails{bondline.LineForTest(7301, synthDEBill, "EUR", marketcal.UTCDay(now).AddDate(0, 0, 40))}
		src.quotes[7301] = bondline.QuoteForTest(99.8)
		plan, _ := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000, "EUR": 60000, "CHF": 60000}), src)
		var rows []rpc.TradeProposal
		for _, cp := range plan.Currencies {
			if cp.Side != "" {
				rows = append(rows, cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp))
			}
		}
		if len(rows) != 2 {
			t.Fatalf("%s rows = %d", tc.mode, len(rows))
		}
		for _, row := range rows {
			var codes []string
			for _, b := range row.Blockers {
				codes = append(codes, b.Code)
				if b.Message == "" || b.Action == "" {
					t.Fatalf("blocker without message or action: %+v", b)
				}
			}
			active := tc.mode == rpc.CashSweepModeActive
			// A shadow row keeps its generated state behind shadow_mode, as a
			// shadow budget row does.
			if !slices.Equal(codes, tc.codes) || !row.NeverSkipVeto || row.AutomaticEligible() != active ||
				row.State != rpc.TradeProposalStateGenerated || row.Shadow != !active || row.Bucket != rpc.TradeProposalBucketCashSweep {
				t.Fatalf("%s/reviewed %v row = %+v codes %v", tc.mode, tc.reviewed, row, codes)
			}
			if row.Action != rpc.OrderActionBuy || row.PositionEffect != rpc.OrderPositionEffectOpen || !ibkrlib.IsBillOrBond(row.SecType) || row.SecType != row.Contract.SecType || row.Contract.ConID <= 0 ||
				row.CashSweep.Currency != row.Contract.Currency || row.CashSweep.Bill == nil || row.Contract.ConID != row.CashSweep.Bill.ConID {
				t.Fatalf("invest row = %+v", row)
			}
			if !active && !strings.Contains(row.Blockers[0].Message, "cash sweep") {
				t.Fatalf("shadow blocker names another bucket: %+v", row.Blockers[0])
			}
			if got := slices.Contains(row.Details, rpc.CashSweepTaxUnreviewedDetail); got == tc.reviewed {
				t.Fatalf("%s/reviewed %v tax detail present = %v: %v", tc.mode, tc.reviewed, got, row.Details)
			}
		}
		if plan.Status.TaxReviewed != tc.reviewed {
			t.Fatalf("%s/reviewed %v status tax_reviewed = %v", tc.mode, tc.reviewed, plan.Status.TaxReviewed)
		}
	}
	// Keys are stable per currency, side and contract while the rung moves,
	// and change with the bill.
	first, again := cashSweepKey("USD", "invest", "us_tbill", 7101), cashSweepKey("USD", "invest", "us_tbill", 7101)
	if first != again || first == cashSweepKey("CAD", "invest", "us_tbill", 7101) || first == cashSweepKey("USD", "redeem", "us_tbill", 7101) ||
		first == cashSweepKey("USD", "invest", "us_tbill", 7102) {
		t.Fatal("sweep keys are not stable per currency, side and bill")
	}
	// A row built straight from the plan, without resolution, names no bill
	// and is blocked: there is nothing to order.
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": 60000}), now)
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, plan.Currencies[0])
	if row.AutomaticEligible() || len(row.Blockers) != 1 || row.Blockers[0].Code != rpc.CashSweepStateInstrumentUnresolved {
		t.Fatalf("unresolved row = %+v", row)
	}
	if _, ok := cashSweepOpenException(row); ok {
		t.Fatal("an unresolved row passed the typed exception")
	}
}

// Preview and Submit refuse a shadow sweep row with the sweep's own
// shadow_mode before any broker call.
func TestCashSweepShadowRowRefusedByPreviewAndSubmit(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": 60000}), now)
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, plan.Currencies[0])
	row.Revision = "rev-1"
	// Strip the row's own blockers: the shadow gate alone must refuse it.
	row.Blockers, row.State = nil, rpc.TradeProposalStateGenerated
	engine := &proposalEngine{
		server: &Server{cfg: &config.Resolved{}},
		now:    func() time.Time { return now },
		resolve: func(_ context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
			return row, nil, nil
		},
	}
	preview, err := engine.Preview(context.Background(), rpc.TradeProposalPreviewParams{Key: row.Key, Revision: row.Revision})
	if err != nil || preview.Accepted || len(preview.Blockers) != 1 || preview.Blockers[0].Code != "shadow_mode" || !strings.Contains(preview.Blockers[0].Action, "[cash.sweep]") {
		t.Fatalf("preview = %+v err %v", preview, err)
	}
	for _, fastPath := range []bool{false, true} {
		submit, err := engine.Submit(context.Background(), rpc.TradeProposalSubmitParams{Key: row.Key, Revision: row.Revision, FastPath: fastPath})
		if err != nil || submit.Accepted || submit.OrderRef != "" || len(submit.Blockers) != 1 || submit.Blockers[0].Code != "shadow_mode" {
			t.Fatalf("submit(fast_path=%v) = %+v err %v", fastPath, submit, err)
		}
	}
	// A budget row keeps its own shadow wording.
	if b := shadowProposalBlockers(rpc.TradeProposal{Bucket: rpc.TradeProposalBucketBudgetReduction, Shadow: true}); len(b) != 1 || !strings.Contains(b[0].Message, "budget reduction") {
		t.Fatalf("budget shadow blocker = %+v", b)
	}
}

// The close_reduce_only carve-out (O1) is a typed exception: a cash_sweep
// buy opening or increasing the row's own resolved bill, a vocabulary
// instrument of the row's currency, within the free cash it was planned
// against, at its own limit and within max_order_notional. Nothing else
// passes the effect gate, and BOND passes the security-type gate only there.
func TestCashSweepCloseReduceOnlyException(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), usBillSource(now))
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashplan.Plan{Status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeActive}}, got["USD"])
	x, ok := cashSweepOpenException(row)
	// Free 55,000 USD buys 55 bills of 1,000 face.
	if !ok || x.Currency != "USD" || x.Instrument != "us_tbill" || x.MaxQuantity != 55 || x.ConID != row.Contract.ConID || x.FacePerUnit != 1000 || x.MaxCost != 55000 {
		t.Fatalf("exception = %+v %v", x, ok)
	}
	preview := func(qty int, limit float64, effect string) *rpc.OrderPreviewResult {
		p := &rpc.OrderPreviewResult{AsOf: now, Draft: rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: qty, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, LimitPrice: limit,
			Contract: row.Contract, Source: orderbook.SourceProposals, Bond: cashSweepOrderTerms(row)}, BaseCurrency: "EUR", NotionalCurrency: "USD",
			Notional: float64(qty) * 1000 * limit / 100, NotionalBase: float64(qty) * 1000 * limit / 100 * 0.9,
			WhatIf: rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true, Margin: &rpc.OrderMarginImpact{
				Currency: "EUR", InitialMarginBefore: new(0.0), InitialMarginAfter: new(float64(qty) * 1000 * limit / 100 * 0.9),
				CommissionCurrency: "USD", MaxCommission: new(1.0)}}}
		p.Position.Effect = effect
		return p
	}
	if !x.admits(preview(55, 99.6, rpc.OrderPositionEffectOpen)) || !x.admits(preview(1, 99.6, rpc.OrderPositionEffectIncrease)) ||
		x.admits(preview(56, 99.6, rpc.OrderPositionEffectOpen)) || x.admits(preview(1, 99.6, rpc.OrderPositionEffectFlip)) || x.admits(preview(0, 99.6, rpc.OrderPositionEffectOpen)) {
		t.Fatal("admits is wider than the planned buy")
	}
	// A price above par would cost more than the free cash.
	if x.admits(preview(55, 100.5, rpc.OrderPositionEffectOpen)) {
		t.Fatal("a buy costing more than the free cash passed")
	}
	other := preview(55, 99.6, rpc.OrderPositionEffectOpen)
	other.Draft.Contract.ConID++
	if x.admits(other) {
		t.Fatal("another contract passed")
	}
	capped := x
	capped.MaxBaseNotional = 10000
	if capped.admits(preview(55, 99.6, rpc.OrderPositionEffectOpen)) {
		t.Fatal("a buy above max_order_notional passed")
	}
	for name, change := range map[string]func(*rpc.TradeProposal){
		"another bucket":       func(p *rpc.TradeProposal) { p.Bucket = rpc.TradeProposalBucketBudgetReduction },
		"a sell":               func(p *rpc.TradeProposal) { p.Action = rpc.OrderActionSell },
		"a reduce":             func(p *rpc.TradeProposal) { p.PositionEffect = rpc.OrderPositionEffectReduce },
		"a flip":               func(p *rpc.TradeProposal) { p.PositionEffect = rpc.OrderPositionEffectFlip },
		"another currency":     func(p *rpc.TradeProposal) { p.Contract.Currency = "EUR" },
		"a bill of another":    func(p *rpc.TradeProposal) { p.CashSweep.Instrument = "de_bubill" },
		"none":                 func(p *rpc.TradeProposal) { p.CashSweep.Instrument = "none" },
		"the ETF":              func(p *rpc.TradeProposal) { p.CashSweep.Instrument = "etf" },
		"outside the vocab":    func(p *rpc.TradeProposal) { p.CashSweep.Instrument = "corporate_bond" },
		"more than free cash":  func(p *rpc.TradeProposal) { p.MaxQuantity, p.Quantity = 56, 56 },
		"no sweep block":       func(p *rpc.TradeProposal) { p.CashSweep = nil },
		"a redemption block":   func(p *rpc.TradeProposal) { p.CashSweep.Side = rpc.CashSweepSideRedeem },
		"a position unit":      func(p *rpc.TradeProposal) { p.CashSweep.QuantityUnit = rpc.CashSweepQuantityPosition },
		"another unit":         func(p *rpc.TradeProposal) { p.CashSweep.QuantityUnit = rpc.BondQuantityUnitFace1 },
		"quantity above max":   func(p *rpc.TradeProposal) { p.Quantity = p.MaxQuantity + 1 },
		"no quantity":          func(p *rpc.TradeProposal) { p.Quantity = 0 },
		"no currency on block": func(p *rpc.TradeProposal) { p.CashSweep.Currency = "" },
		"no bill":              func(p *rpc.TradeProposal) { p.CashSweep.Bill = nil },
		"another contract":     func(p *rpc.TradeProposal) { p.Contract.ConID++ },
		"a stock":              func(p *rpc.TradeProposal) { p.Contract.SecType = "STK" },
		"no order cap":         func(p *rpc.TradeProposal) { p.CashSweep.MaxOrderNotionalBase = 0 },
	} {
		p := row
		block := *row.CashSweep
		p.CashSweep = &block
		change(&p)
		if _, ok := cashSweepOpenException(p); ok {
			t.Fatalf("%s passed the exception", name)
		}
	}
	// Through the preview safety gate: the sweep row passes the effect and
	// security-type checks; the same buy under another bucket fails all
	// three.
	codes := func(p rpc.TradeProposal, preview *rpc.OrderPreviewResult) []string {
		var out []string
		for _, b := range proposalPreviewSafetyBlockers(p, preview) {
			out = append(out, b.Code)
		}
		return out
	}
	if got := codes(row, preview(55, 99.6, rpc.OrderPositionEffectOpen)); len(got) != 0 {
		t.Fatalf("sweep row gate codes = %v", got)
	}
	bystander := row
	bystander.Bucket, bystander.CashSweep = rpc.TradeProposalBucketRiskReduction, nil
	if got := codes(bystander, preview(55, 99.6, rpc.OrderPositionEffectOpen)); !slices.Contains(got, "proposal_effect_not_close_reduce") ||
		!slices.Contains(got, "preview_effect_not_close_reduce") || !slices.Contains(got, "unsupported_security_type") {
		t.Fatalf("a non-sweep bond buy passed the gate: %v", got)
	}
	if got := codes(row, preview(56, 99.6, rpc.OrderPositionEffectOpen)); !slices.Contains(got, "preview_effect_not_close_reduce") {
		t.Fatalf("an oversized sweep buy passed: %v", got)
	}
	// Above par the planned units would cost more than the free cash: the
	// exception names that bound, not the effect.
	if got := codes(row, preview(55, 100.5, rpc.OrderPositionEffectOpen)); !slices.Equal(got, []string{"cash_sweep_cost_above_free_cash"}) {
		t.Fatalf("an above-par buy = %v", got)
	}
	tight := row
	block := *row.CashSweep
	block.MaxOrderNotionalBase = 40000 // 54,780 USD at 0.9 is 49,302 EUR
	tight.CashSweep = &block
	if got := codes(tight, preview(55, 99.6, rpc.OrderPositionEffectOpen)); !slices.Equal(got, []string{"cash_sweep_above_max_order_notional"}) {
		t.Fatalf("a buy above max_order_notional = %v", got)
	}
	noTerms := preview(55, 99.6, rpc.OrderPositionEffectOpen)
	noTerms.Draft.Bond = nil
	if got := codes(row, noTerms); !slices.Contains(got, "unsupported_security_type") {
		t.Fatalf("a bond draft without its bill terms passed: %v", got)
	}
}

// Invariants over random books: no row converts, buys outside the
// vocabulary or the maturity window, or exceeds free cash; a currency never
// invests and redeems at once; and neither side, applied, turns into the
// other on the next plan.
func TestCashSweepInvariantsOverRandomBooks(t *testing.T) {
	now := cashSweepTestNow()
	rng := rand.New(rand.NewPCG(7, 9))
	currencies := []string{"USD", "EUR", "GBP", "CAD", "CHF"}
	bills := map[string]string{"USD": policyfiles.SweepUSTBill, "EUR": policyfiles.SweepDEBubill, "GBP": policyfiles.SweepUKTBill, "CAD": policyfiles.SweepCATBill}
	sides := map[string]int{}
	for i := range 2000 {
		policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1000+rng.Float64()*100000)
		in := cashSweepTestInput(nil)
		in.BaseCurrency = "EUR"
		for _, ccy := range currencies {
			if rng.IntN(4) == 0 {
				continue
			}
			in.Ledger[ccy] = cashplan.LedgerRow{Observed: true, TradeDate: rng.Float64() * 40000, ExchangeRate: 0.5 + rng.Float64()}
			in.Commitments.ByCurrency[ccy] = rng.Float64() * 5000
			in.Settlement.SaleProceeds[ccy] = rng.Float64() * 3000
			in.Settlement.PurchaseCosts[ccy] = rng.Float64() * 3000
			if rng.IntN(2) == 0 {
				in.Holdings[ccy] = []cashplan.Holding{cashSweepTestBill(1000+i, ccy, cmp.Or(bills[ccy], policyfiles.SweepETF), float64(1+rng.IntN(20)), 2+rng.IntN(120))}
			}
		}
		plan := cashplan.PlanFor(policy, in, now)
		for _, cp := range plan.Currencies {
			ccy := cp.Status.Currency
			sides[cp.Side]++
			switch cp.Side {
			case rpc.CashSweepSideInvest:
				if float64(cp.Quantity) > cp.Free+1e-6 || float64(cp.Quantity) < *policy.Cash.Sweep.ForCurrency(ccy).MinTranche-1 {
					t.Fatalf("book %d: planned amount out of bounds: %+v", i, cp.Status)
				}
				// Resolved at a price either side of par, the order stays in
				// the bill's units on its grid, within free cash in face and
				// in cost.
				resolved := cashSweepTestResolve(cp, 99+2*rng.Float64(), now)
				if resolved.Side == "" {
					continue
				}
				sides["resolved"]++
				row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, resolved)
				conv := bondline.ConventionOf(resolved.Bill.Instrument)
				face := float64(row.Quantity) * conv.FacePerUnit
				cost := face * *resolved.Bill.Price / 100
				if row.Contract.Currency != ccy || !policyfiles.SweepInstrumentAllowed(cp.Instrument, ccy) || cp.Instrument == "none" || row.Quantity < 1 ||
					face > cp.Free+1e-6 || cost > cp.Free+1e-6 || resolved.Rules.CheckQuantity(row.Quantity) != nil ||
					cp.TargetDays < 28 || cp.TargetDays > policy.Cash.Sweep.ForCurrency(ccy).MaxMaturityDays {
					t.Fatalf("book %d: invest row out of bounds: %+v / %+v", i, row, cp.Status)
				}
				if _, ok := cashSweepOpenException(row); !ok {
					t.Fatalf("book %d: planned buy is outside the typed exception: %+v", i, row.CashSweep)
				}
				// Applied as a working order, the buy never turns into a sale.
				next := in
				next.Commitments.ByCurrency = maps.Clone(in.Commitments.ByCurrency)
				next.Commitments.ByCurrency[ccy] += cost
				if again := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, next, now), ccy); again.Side == rpc.CashSweepSideRedeem {
					t.Fatalf("book %d: invest alternated into redeem: %+v", i, again.Status)
				}
			case rpc.CashSweepSideRedeem:
				if cp.Holding.Row.Currency != ccy || cp.Quantity < 1 || float64(cp.Quantity) > cp.Holding.Row.Quantity {
					t.Fatalf("book %d: redeem out of bounds: %+v", i, cp)
				}
				// Applied as a pending sale, the redemption never turns into
				// a buy.
				next := in
				next.Settlement.EquivalentSales = maps.Clone(in.Settlement.EquivalentSales)
				next.Settlement.SaleProceeds = maps.Clone(in.Settlement.SaleProceeds)
				proceeds := float64(cp.Quantity) * cp.Holding.MarketValue / cp.Holding.Row.Quantity
				next.Settlement.EquivalentSales[ccy] += proceeds
				next.Settlement.SaleProceeds[ccy] += proceeds
				next.Ledger = maps.Clone(in.Ledger)
				row := next.Ledger[ccy]
				row.TradeDate += proceeds
				next.Ledger[ccy] = row
				if again := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, next, now), ccy); again.Side == rpc.CashSweepSideInvest {
					t.Fatalf("book %d: redeem alternated into invest: %+v", i, again.Status)
				}
			}
			// Unchanged inputs, unchanged verdict.
			if again := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), ccy); again.Side != cp.Side || again.Quantity != cp.Quantity {
				t.Fatalf("book %d: the plan moved on unchanged inputs", i)
			}
		}
	}
	if sides[rpc.CashSweepSideInvest] < 100 || sides[rpc.CashSweepSideRedeem] < 100 || sides[""] < 100 || sides["resolved"] < 100 {
		t.Fatalf("the random books did not exercise every side: %v", sides)
	}
}

// Fills inside the settlement window are summed per currency from each
// order's cumulative fills; a conversion, a bond fill or a fill without a
// currency makes the affected currencies unknown; fills before the window
// have settled.
func TestCashSweepSettlementFromJournal(t *testing.T) {
	now := cashSweepTestNow()
	since := cashplan.SettlementWindowStart(now)
	if since != time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("window start = %v", since)
	}
	if monday := cashplan.SettlementWindowStart(time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)); monday.Weekday() != time.Friday {
		t.Fatalf("a Monday's window starts %v", monday)
	}
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	view := func(ref, action, secType, ccy string, mult int) rpc.OrderView {
		return rpc.OrderView{OrderRef: ref, Account: "DU1234567", Mode: "paper", Action: action, SecType: secType, Currency: ccy, Multiplier: mult}
	}
	views := []rpc.OrderView{
		view("a", "SELL", "STK", "USD", 0),
		view("b", "BUY", "OPT", "USD", 100),
		view("c", "SELL", "STK", "EUR", 0),
	}
	events := map[string][]rpc.OrderEvent{
		// Two partial fills: one before the window (settled), one inside.
		orderbook.OrderViewKey(views[0]): {{At: since.Add(-time.Hour), Filled: 10, AvgFillPrice: 100}, {At: since.Add(time.Hour), Filled: 30, AvgFillPrice: 110}},
		orderbook.OrderViewKey(views[1]): {{At: now.Add(-time.Hour), Filled: 2, AvgFillPrice: 1.5}},
		orderbook.OrderViewKey(views[2]): {{At: since.Add(-2 * time.Hour), Filled: 5, AvgFillPrice: 20}},
	}
	got := cashplan.SettlementFrom(views, orderbook.OrderRowsForTest(events), scope, since)
	// USD sale: cumulative 30×110 − 10×100 = 2,300 inside the window.
	if !got.Known || math.Abs(got.SaleProceeds["USD"]-2300) > 1e-9 || math.Abs(got.PurchaseCosts["USD"]-300) > 1e-9 || got.SaleProceeds["EUR"] != 0 || len(got.Unknown) != 0 {
		t.Fatalf("settlement = %+v", got)
	}
	// A bond in a currency without a bill convention cannot be valued (a CAD
	// bond is: cash_sweep_orders_test.go).
	views = append(views, view("d", "BUY", "BOND", "CHF", 0), view("e", "BUY", "CASH", "USD", 0))
	events[orderbook.OrderViewKey(views[3])] = []rpc.OrderEvent{{At: now, Filled: 1, AvgFillPrice: 99}}
	events[orderbook.OrderViewKey(views[4])] = []rpc.OrderEvent{{At: now, Filled: 1000, AvgFillPrice: 1.1}}
	got = cashplan.SettlementFrom(views, orderbook.OrderRowsForTest(events), scope, since)
	if got.Unknown["CHF"] == "" || got.Unknown[""] == "" {
		t.Fatalf("unknown = %+v", got.Unknown)
	}
	// Another account's fills do not count.
	other := view("f", "SELL", "STK", "USD", 0)
	other.Account = "DU7654321"
	got = cashplan.SettlementFrom([]rpc.OrderView{other}, orderbook.OrderRowsForTest(map[string][]rpc.OrderEvent{orderbook.OrderViewKey(other): {{At: now, Filled: 1, AvgFillPrice: 1}}}), scope, since)
	if got.SaleProceeds["USD"] != 0 {
		t.Fatalf("another account's fill counted: %+v", got)
	}
	// The daemon started inside the window: its journal cannot vouch for it.
	engine := &proposalEngine{server: &Server{startedAt: now.Add(-time.Hour)}}
	if st := engine.cashSweepSettlement(scope, now); st.Known || !strings.Contains(st.Reason, "since the daemon started") {
		t.Fatalf("journal gap = %+v", st)
	}
	engine.server.startedAt = since.Add(-time.Hour)
	if st := engine.cashSweepSettlement(scope, now); st.Known || !strings.Contains(st.Reason, "no order journal") {
		t.Fatalf("no journal = %+v", st)
	}
}

// The engine emits nothing while the bucket is off, and the snapshot helpers
// count and deep-copy what it emits.
func TestCashSweepEngineGateCountsAndClone(t *testing.T) {
	engine := &proposalEngine{}
	now := cashSweepTestNow()
	if rows, st := engine.cashSweepProposals(context.Background(), policyfiles.DefaultProtection(), rpc.ProtectionPolicyStatus{}, nil, nil, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{}, now); rows != nil || st != nil {
		t.Fatal("a policy without the sweep generated sweep output")
	}
	// Enabled without a current account: every declared currency reads
	// cash_unavailable and nothing is generated.
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	delete(policy.Cash.Sweep.Currency, "EUR")
	setSweepCcy(policy.Cash.Sweep, "USD", func(*policyfiles.SweepCurrency) {})
	rows, st := engine.cashSweepProposals(context.Background(), policy, rpc.ProtectionPolicyStatus{}, nil, nil, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{}, now)
	if rows != nil || st == nil || st.Reason == "" || len(st.Currencies) != 1 || st.Currencies[0].State != rpc.CashSweepStateCashUnavailable || st.Rows != 0 {
		t.Fatalf("no account = %+v rows %v", st, rows)
	}
	plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": 60000}), now)
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, plan.Currencies[0])
	proposals := []rpc.TradeProposal{row, {Bucket: rpc.TradeProposalBucketTrailingStop}}
	if n, shadow := cashSweepCounts(proposals); n != 1 || shadow != 1 {
		t.Fatalf("counts = %d %d", n, shadow)
	}
	snap := rpc.TradeProposalSnapshot{Proposals: proposals, CashSweep: &plan.Status}
	copied := proposalrow.CloneSnapshot(snap)
	copied.Proposals[0].CashSweep.Free = -1
	copied.CashSweep.Currencies[0].Instruments[0] = "changed"
	*copied.CashSweep.Currencies[0].Cash = -1
	if snap.Proposals[0].CashSweep.Free == -1 || snap.CashSweep.Currencies[0].Instruments[0] == "changed" || *snap.CashSweep.Currencies[0].Cash == -1 {
		t.Fatal("the snapshot clone shares sweep state")
	}
}

// The brief's cash row and rule 14's evidence appear only while the sweep is
// enabled; an unclassified holding leaves equivalents unavailable, never
// zero.
func TestCashSweepCashLikeRows(t *testing.T) {
	acct := &rpc.AccountResult{AccountID: "DU1234567", BaseCurrency: "EUR",
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 12000, CashObserved: true, ExchangeRate: 0.9}},
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 8000, CashObserved: true, ExchangeRate: 1},
		Authority: &rpc.AccountDataAuthority{Scope: rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}, Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent,
			Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}},
	}
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "CCC", SecType: "BOND", Currency: "USD", Quantity: 5}}}
	rows, reason, ok := cashplan.CashLike(&policyfiles.CashSweep{Enabled: true}, acct, pos, true)
	if !ok || reason != "" || len(rows) != 2 {
		t.Fatalf("rows = %+v %q %v", rows, reason, ok)
	}
	eur, usd := rows[0], rows[1]
	if eur.Currency != "EUR" || *eur.Cash != 8000 || *eur.CashEquivalents != 0 || *eur.CashLike != 8000 {
		t.Fatalf("EUR = %+v", eur)
	}
	if usd.Currency != "USD" || *usd.Cash != 12000 || usd.CashEquivalents != nil || usd.CashLike != nil {
		t.Fatalf("USD = %+v", usd)
	}
	// Positions not current: no currency's equivalents are known.
	rows, _, _ = cashplan.CashLike(&policyfiles.CashSweep{Enabled: true}, acct, nil, false)
	for _, row := range rows {
		if row.CashEquivalents != nil {
			t.Fatalf("equivalents without positions: %+v", row)
		}
	}
	// A server without the sweep enabled serves neither the row nor the
	// evidence.
	s := &Server{
		policies: policyRuntime{
			protectionPolicies: newProtectionPolicyManager("", false, 0, nil),
		},
	}
	s.policies.protectionPolicies.reload()
	if s.briefCashRow(acct, pos, true) != nil || s.rulebookCashLike(acct, pos, true) != nil {
		t.Fatal("cash-like figures served without the sweep")
	}
}

// Bind a sweep's actual bill and whole order units to its revision. Cash
// movements that do not change the order leave the veto window stable;
// a larger order, a different bill or its disappearance requires new review.
func TestCashSweepRevisionBindsWholeOrderUnits(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	stop := rpc.TradeProposal{Key: "trailing_stop:1", Bucket: rpc.TradeProposalBucketTrailingStop, Quantity: 100, PositionEffect: rpc.OrderPositionEffectClose}
	revision := func(cash float64) string {
		plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": cash}), now)
		cashplan.ResolveBills(context.Background(), usBillSource(now), policy.Cash.Sweep, &plan, now)
		rows := []rpc.TradeProposal{stop}
		for _, cp := range plan.Currencies {
			if cp.Side != "" {
				rows = append(rows, cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp))
			}
		}
		return proposalrow.ListRevision(rpc.Fingerprint{Key: "p"}, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}, rows)
	}
	if revision(60000) != revision(60001) {
		t.Fatal("cash movement below one order unit moved the revision")
	}
	if revision(60000) == revision(61000) || revision(60000) == revision(5000) {
		t.Fatal("a changed sweep order did not move the revision")
	}
	before := revision(60000)
	stop.Quantity = 50
	if revision(60000) == before {
		t.Fatal("the revision no longer binds the other rows")
	}
}
