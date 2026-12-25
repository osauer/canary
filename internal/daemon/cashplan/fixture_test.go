// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"context"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// interestSide is an available broker credit rate for a sweep test.
func interestSide(rate float64) *rpc.CashInterestSide {
	return &rpc.CashInterestSide{State: rpc.CashInterestStateAvailable, Rate: new(rate), Tier: "2", ValueDate: "2026-09-29",
		Balance: new(30000.0), BalanceSource: rpc.CashInterestBalanceLedger}
}

// interestFixture parses the synthetic tiers statement the
// parser tests use: USD credit tiers on 2026-10-08 and 2026-10-09, an EUR
// debit tier and a negative CHF credit tier on 2026-10-09.
func interestFixture(t *testing.T) []flexstmt.Statement {
	t.Helper()
	data, err := os.ReadFile("../../flexstmt/testdata/interest-tiers-synthetic.xml")
	if err != nil {
		t.Fatal(err)
	}
	statements, err := flexstmt.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return statements
}

// Monday after the fixture's Friday value date: one business day apart.
var interestNow = time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)

func settledScheduleFixture(ccy string, amounts ...float64) ibkrlib.SettledCashSchedule {
	s := ibkrlib.SettledCashSchedule{Currency: ccy, Status: "observed", ReceivedAt: time.Date(2026, 10, 2, 7, 38, 0, 0, time.UTC)}
	for i, amount := range amounts {
		s.Points = append(s.Points, ibkrlib.SettledCashPoint{Date: time.Date(2026, 10, 2+3*i, 0, 0, 0, 0, time.UTC), Amount: amount})
	}
	return s
}

func settledScheduleCapture(status string, schedules ...ibkrlib.SettledCashSchedule) *ibkrlib.SettledCashScheduleCapture {
	out := &ibkrlib.SettledCashScheduleCapture{StreamStatus: status, Schedules: map[string]ibkrlib.SettledCashSchedule{}}
	for _, s := range schedules {
		out.Schedules[s.Currency] = s
	}
	return out
}

func borrowedSweepInput(cash map[string]float64) Input {
	return sizedSweepInput(200000, cash)
}

func hasBlocker(blockers []rpc.TradingBlocker, code string) bool {
	return slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == code })
}

type fakeGermanBillSource struct {
	*fakeBillSource
	issuer    bondsource.GermanBill
	issuerErr error
}

func (f *fakeGermanBillSource) GermanBill(_ context.Context, _ string, now time.Time) (bondsource.GermanBill, time.Time, error) {
	return f.issuer, now, f.issuerErr
}

func syntheticGermanBoundSource(now time.Time) (*fakeGermanBillSource, ibkrlib.BondContractDetails) {
	date := marketcal.UTCDay(now).AddDate(0, 0, 100)
	line := bondline.LineForTest(8451, synthDEBill, "EUR", date)
	line.Maturity = ""
	line.IssueDate = ""
	line.CUSIPField = "IBCID8451"
	line.SecIDs = nil
	line.SecType = "BILL"
	src := &fakeGermanBillSource{fakeBillSource: &fakeBillSource{byID: map[string][]ibkrlib.BondContractDetails{synthDEBill: {line}}, quotes: map[int]rpc.BondQuote{8451: bondline.QuoteForTest(99.5)}}, issuer: bondsource.GermanBill{ISIN: synthDEBill, IssueDate: marketcal.UTCDay(now).AddDate(0, 0, -200), MaturityDate: date, FetchedAt: now.Add(-time.Minute)}}
	return src, line
}

var usBillRules = ibkrlib.BondOrderRules{MinTick: 0.0001, MinSize: 1, SizeIncrement: 1}

const synthCUSIP35 = "912797ZZ3"

const synthCUSIP60 = "912797ZY6"

const synthCUSIP90 = "912797ZX8"

const synthCUSIPOld = "912797ZW0"

const synthDEBill = "DE000BU0ZZ19"

const synthDEBill2 = "DE000BU0ZZ27"

const synthGBBill = "GB00ZZZZZZ11"

// fakeBillSource answers from maps keyed by identifier and contract id.
type fakeBillSource struct {
	bills    []bondsource.USBill
	at       time.Time
	reason   string
	byID     map[string][]ibkrlib.BondContractDetails
	lineErr  map[string]error
	quotes   map[int]rpc.BondQuote
	quoteErr map[int]error
	asked    []string
	// askedTypes are the security types each identifier was asked as.
	askedTypes map[string][]string
	// heldLines answer a held contract id's lookup; heldTypes are the types
	// each held lookup asked.
	heldLines map[int][]ibkrlib.BondContractDetails
	heldTypes [][]string
}

func (f *fakeBillSource) Held(_ context.Context, conID int, _ string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	f.heldTypes = append(f.heldTypes, secTypes)
	lines, ok := f.heldLines[conID]
	if !ok {
		return nil, bondline.ErrLookupPending
	}
	return lines, nil
}

func (f *fakeBillSource) USBills(time.Time) ([]bondsource.USBill, time.Time, string) {
	return f.bills, f.at, f.reason
}

func (f *fakeBillSource) Lines(_ context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	f.asked = append(f.asked, idType+":"+id+":"+ccy)
	if f.askedTypes == nil {
		f.askedTypes = map[string][]string{}
	}
	f.askedTypes[id] = secTypes
	if err := f.lineErr[id]; err != nil {
		return nil, err
	}
	return f.byID[id], nil
}

func (f *fakeBillSource) Quote(_ context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
	if err := f.quoteErr[line.ConID]; err != nil {
		return rpc.BondQuote{}, err
	}
	q, ok := f.quotes[line.ConID]
	if !ok {
		return rpc.BondQuote{StaleReason: "no price arrived"}, nil
	}
	return q, nil
}

// usBillSource lists four issued bills (20, 35, 60 and 90 days) and one
// announced but not yet issued, each resolvable and quoted live.
func usBillSource(now time.Time) *fakeBillSource {
	day := marketcal.UTCDay(now)
	bill := func(cusip string, days, issuedDaysAgo int) bondsource.USBill {
		return bondsource.USBill{CUSIP: cusip, IssueDate: day.AddDate(0, 0, -issuedDaysAgo).Format(time.DateOnly), MaturityDate: day.AddDate(0, 0, days).Format(time.DateOnly)}
	}
	src := &fakeBillSource{at: now.Add(-time.Hour), byID: map[string][]ibkrlib.BondContractDetails{}, quotes: map[int]rpc.BondQuote{}}
	src.bills = []bondsource.USBill{bill(synthCUSIPOld, 20, 10), bill(synthCUSIP35, 35, 20), bill(synthCUSIP60, 60, 30), bill(synthCUSIP90, 90, 1), bill("912797ZV2", 30, -7)}
	for i, b := range src.bills {
		maturity, _ := time.Parse(time.DateOnly, b.MaturityDate)
		conID := 7100 + i
		src.byID[b.CUSIP] = []ibkrlib.BondContractDetails{bondline.LineForTest(conID, b.CUSIP, "USD", maturity)}
		src.quotes[conID] = bondline.QuoteForTest(99.5 + float64(i)/10)
	}
	return src
}

func planAndResolve(t *testing.T, policy policyfiles.Protection, in Input, src BillSource) (Plan, map[string]CurrencyPlan) {
	t.Helper()
	now := testNow()
	plan := PlanFor(policy, in, now)
	ResolveBills(context.Background(), src, policy.Cash.Sweep, &plan, now)
	byCcy := map[string]CurrencyPlan{}
	for i, cp := range plan.Currencies {
		if st := plan.Status.Currencies[i]; st.Currency != cp.Status.Currency || st.State != cp.Status.State || st.Reason != cp.Status.Reason ||
			!slices.Equal(st.Evidence, cp.Status.Evidence) || (st.Bill == nil) != (cp.Status.Bill == nil) {
			t.Fatalf("status and plan diverged for %s", cp.Status.Currency)
		}
		byCcy[cp.Status.Currency] = cp
	}
	return plan, byCcy
}

// ownerSizedSweepPolicy writes the owner's numbers: floor 10,000, 10% of
// NLV, orders 20,000 to max(50,000, 10% of NLV) on a 1,000 grid, keep_cash
// 5,000.
func ownerSizedSweepPolicy() policyfiles.Protection {
	p := testPolicy(rpc.CashSweepModeActive, 50000)
	b := p.Cash.Sweep
	b.ReserveFloorBase, b.ReservePctNLV = new(10000.0), new(10.0)
	b.MinOrderNotional, b.MaxOrderPctNLV = new(20000.0), new(10.0)
	b.BillsExemptFromTradingMaxNotional = new(true)
	b.OrderStepBase = new(1000.0)
	for ccy, c := range b.Currency {
		c.MinTranche = nil
		b.Currency[ccy] = c
	}
	return p
}

func sizedSweepInput(nlv float64, cash map[string]float64) Input {
	in := testInput(cash)
	in.NLVBase = new(nlv)
	in.PlannedNeeds = PlannedNeeds{Reason: PlannedNeedsUnavailable}
	return in
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// testNow is a Wednesday, so the settlement window and the next
// business day are one calendar day either side.
func testNow() time.Time { return time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC) }

// testPolicy enables the sweep with a cap far above any fixture's
// free cash unless a test sets one.
func testPolicy(mode string, maxOrderNotional float64) policyfiles.Protection {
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

// testInput is a clean book in base EUR: the given trade-date cash
// per currency (USD at 0.9 EUR), a settled window, no commitments, no
// holdings.
func testInput(cash map[string]float64) Input {
	in := Input{
		BaseCurrency: "EUR",
		Ledger:       map[string]LedgerRow{},
		Settlement:   Settlement{Known: true, Unknown: map[string]string{}, SaleProceeds: map[string]float64{}, PurchaseCosts: map[string]float64{}, EquivalentSales: map[string]float64{}},
		Commitments:  Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}},
		Holdings:     map[string][]Holding{},
		Unclassified: map[string]string{},
	}
	for ccy, v := range cash {
		rate := 1.0
		if ccy == "USD" {
			rate = 0.9
		}
		in.Ledger[ccy] = LedgerRow{Observed: true, TradeDate: v, ExchangeRate: rate}
	}
	return in
}

// testBill is a held vocabulary bill: face value in units of 1,000
// at 99% of face, maturing days after testNow.
func testBill(conID int, ccy, instrument string, units float64, days int) Holding {
	mv := units * 1000 * 0.99
	return Holding{
		Row:        rpc.PositionView{Symbol: "BBB", SecType: "BOND", ConID: conID, Currency: ccy, Quantity: units, MarketValue: mv},
		Instrument: instrument, Maturity: marketcal.UTCDay(testNow()).AddDate(0, 0, days), FaceValue: units * 1000, MarketValue: mv,
	}
}

func currencyOf(t *testing.T, plan Plan, ccy string) CurrencyPlan {
	t.Helper()
	for _, cp := range plan.Currencies {
		if cp.Status.Currency == ccy {
			return cp
		}
	}
	t.Fatalf("no %s in plan %+v", ccy, plan.Status)
	return CurrencyPlan{}
}

func fundingFixture(now time.Time) *risk.CashSweepFundingEvidence {
	return &risk.CashSweepFundingEvidence{AsOf: now.Add(-time.Minute), ValidUntil: now.Add(time.Minute), ScenarioFingerprint: "synthetic-stress-v1",
		FundingNative: map[string]float64{"EUR": 2000, "USD": 10000}, NAVFloorPassed: true, MarginPassed: true}
}

func fundedInput(cash map[string]float64) Input {
	in := testInput(cash)
	for ccy, row := range in.Ledger {
		row.Settled = new(row.TradeDate)
		in.Ledger[ccy] = row
	}
	return in
}

func setSweepCcy(b *policyfiles.CashSweep, ccy string, change func(*policyfiles.SweepCurrency)) {
	c := b.ForCurrency(ccy)
	change(&c)
	if b.Currency == nil {
		b.Currency = map[string]policyfiles.SweepCurrency{}
	}
	b.Currency[ccy] = c
}
