// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Synthetic bill identifiers with valid check digits; none names a real
// security.
const (
	synthCUSIP35  = "912797ZZ3"
	synthCUSIP60  = "912797ZY6"
	synthCUSIP90  = "912797ZX8"
	synthCUSIPOld = "912797ZW0"
	synthDEBill   = "DE000BU0ZZ19"
	synthDEBill2  = "DE000BU0ZZ27"
	synthFRBill   = "FR0128ZZZZ13"
	synthGBBill   = "GB00ZZZZZZ11"
)

// fakeBillSource answers from maps keyed by identifier and contract id.
type fakeBillSource struct {
	bills    []treasuryBill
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

func (f *fakeBillSource) held(_ context.Context, conID int, _ string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	f.heldTypes = append(f.heldTypes, secTypes)
	lines, ok := f.heldLines[conID]
	if !ok {
		return nil, bondline.ErrLookupPending
	}
	return lines, nil
}

func (f *fakeBillSource) usBills(time.Time) ([]treasuryBill, time.Time, string) {
	return f.bills, f.at, f.reason
}

func (f *fakeBillSource) lines(_ context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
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

func (f *fakeBillSource) quote(_ context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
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
	day := bondline.Day(now)
	bill := func(cusip string, days, issuedDaysAgo int) treasuryBill {
		return treasuryBill{CUSIP: cusip, IssueDate: day.AddDate(0, 0, -issuedDaysAgo).Format(time.DateOnly), MaturityDate: day.AddDate(0, 0, days).Format(time.DateOnly)}
	}
	src := &fakeBillSource{at: now.Add(-time.Hour), byID: map[string][]ibkrlib.BondContractDetails{}, quotes: map[int]rpc.BondQuote{}}
	src.bills = []treasuryBill{bill(synthCUSIPOld, 20, 10), bill(synthCUSIP35, 35, 20), bill(synthCUSIP60, 60, 30), bill(synthCUSIP90, 90, 1), bill("912797ZV2", 30, -7)}
	for i, b := range src.bills {
		maturity, _ := time.Parse(time.DateOnly, b.MaturityDate)
		conID := 7100 + i
		src.byID[b.CUSIP] = []ibkrlib.BondContractDetails{bondline.LineForTest(conID, b.CUSIP, "USD", maturity)}
		src.quotes[conID] = bondline.QuoteForTest(99.5 + float64(i)/10)
	}
	return src
}

func planAndResolve(t *testing.T, policy policyfiles.Protection, in cashSweepInput, src cashSweepBillSource) (cashSweepPlan, map[string]cashSweepCurrencyPlan) {
	t.Helper()
	now := cashSweepTestNow()
	plan := cashSweepPlanFor(policy, in, now)
	cashSweepResolveBills(context.Background(), src, policy.Cash.Sweep, &plan, now)
	byCcy := map[string]cashSweepCurrencyPlan{}
	for i, cp := range plan.currencies {
		if st := plan.status.Currencies[i]; st.Currency != cp.status.Currency || st.State != cp.status.State || st.Reason != cp.status.Reason ||
			!slices.Equal(st.Evidence, cp.status.Evidence) || (st.Bill == nil) != (cp.status.Bill == nil) {
			t.Fatalf("status and plan diverged for %s", cp.status.Currency)
		}
		byCcy[cp.status.Currency] = cp
	}
	return plan, byCcy
}

// Settled cash comes from the broker's ledger field when it is there; the
// journal is the fallback; settlement_unknown only when both are missing.
func TestCashSweepSettledCashFromBroker(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	withBroker := func(settled float64) cashSweepInput {
		in := cashSweepTestInput(map[string]float64{"USD": 60000})
		row := in.Ledger["USD"]
		row.Settled = new(settled)
		in.Ledger["USD"] = row
		return in
	}
	// Journal gap, broker tag present: the broker's figure decides and every
	// unsettled net proceed counts toward keep_cash on the redeem side.
	in := withBroker(52000)
	in.Settlement = cashSweepSettlement{Reason: "the daemon started inside the window"}
	st := cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status
	if st.State != rpc.CashSweepStateInvest || st.SettledCashSource != rpc.CashSweepSettledSourceBroker || *st.SettledCash != 52000 || *st.Cash != 52000 ||
		*st.PendingRedemptions != 8000 || *st.Free != 47000 {
		t.Fatalf("broker settled, journal gap = %+v", st)
	}
	// Journal known too: pending redemptions are the journal's equivalent sales.
	in = withBroker(52000)
	in.Settlement.EquivalentSales["USD"] = 300
	in.Settlement.SaleProceeds["USD"] = 9999 // ignored: the broker's settled cash wins
	st = cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status
	if st.SettledCashSource != rpc.CashSweepSettledSourceBroker || *st.SettledCash != 52000 || *st.PendingRedemptions != 300 {
		t.Fatalf("broker settled, journal known = %+v", st)
	}
	// No broker tag: the journal derivation, labelled as such.
	in = cashSweepTestInput(map[string]float64{"USD": 60000})
	in.Settlement.SaleProceeds["USD"] = 8000
	st = cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status
	if st.SettledCashSource != rpc.CashSweepSettledSourceJournal || *st.SettledCash != 52000 {
		t.Fatalf("journal settled = %+v", st)
	}
	// Neither: settlement_unknown, naming the missing ledger field.
	in.Settlement = cashSweepSettlement{Reason: "no order journal is attached"}
	st = cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status
	if st.State != rpc.CashSweepStateSettlementUnknown || !strings.Contains(st.Reason, "SettledCash") || st.SettledCashSource != "" || st.Cash != nil {
		t.Fatalf("both unknown = %+v", st)
	}
	// A non-finite broker figure is not an observation.
	in = withBroker(0)
	*in.Ledger["USD"].Settled = math.NaN()
	in.Settlement = cashSweepSettlement{Reason: "gap"}
	if st := cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status; st.State != rpc.CashSweepStateSettlementUnknown {
		t.Fatalf("NaN settled = %+v", st)
	}
}

// cash_like is cash plus cash equivalents, present only when both are.
func TestCashSweepStatusCashLike(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := cashSweepTestInput(map[string]float64{"USD": 20000, "EUR": 20000})
	in.Holdings["USD"] = []cashSweepHolding{cashSweepTestBill(801, "USD", "us_tbill", 10, 60)}
	in.Unclassified["EUR"] = "1 bond"
	plan := cashSweepPlanFor(policy, in, now)
	usd, eur := cashSweepCurrencyOf(t, plan, "USD").status, cashSweepCurrencyOf(t, plan, "EUR").status
	if usd.CashLike == nil || *usd.CashLike != 20000+9900 {
		t.Fatalf("USD cash_like = %v", usd.CashLike)
	}
	if eur.CashLike != nil || eur.Cash == nil {
		t.Fatalf("EUR cash_like without equivalents = %v", eur.CashLike)
	}
}

// A held BOND row is a cash equivalent when the bonds section classifies it
// as a vocabulary bill of its own currency; a coupon bond or another
// country's bill is not; an unresolved row makes its currency unclassified.
func TestCashSweepClassifiesHeldBills(t *testing.T) {
	now := cashSweepTestNow()
	day := bondline.Day(now)
	bucket := &policyfiles.CashSweep{Enabled: true}
	pos := &rpc.PositionsResult{
		Stocks: []rpc.PositionView{
			{Symbol: "SYNTHB", SecType: "BOND", ConID: 901, Currency: "USD", Quantity: 5, MarketValue: 4950},
			{Symbol: "SYNTHN", SecType: "BOND", ConID: 902, Currency: "USD", Quantity: 3, MarketValue: 3000},
			{Symbol: "SYNTHD", SecType: "BOND", ConID: 903, Currency: "EUR", Quantity: 20, MarketValue: 19800},
			{Symbol: "SYNTHG", SecType: "BOND", ConID: 905, Currency: "EUR", Quantity: 1, MarketValue: 990},
			{Symbol: "SYNTHU", SecType: "BOND", ConID: 904, Currency: "CAD", Quantity: 1000, MarketValue: 990},
		},
		Bonds: []rpc.PositionBond{
			{ConID: 901, Currency: "USD", Class: rpc.BondClassBill, CUSIP: synthCUSIP35, Maturity: day.AddDate(0, 0, 35).Format(time.DateOnly)},
			{ConID: 902, Currency: "USD", Class: rpc.BondClassBond, CUSIP: "91282CZZ7", Maturity: day.AddDate(0, 0, 200).Format(time.DateOnly)},
			{ConID: 903, Currency: "EUR", Class: rpc.BondClassBill, ISIN: synthDEBill, Maturity: day.AddDate(0, 0, 100).Format(time.DateOnly)},
			{ConID: 905, Currency: "EUR", Class: rpc.BondClassBill, ISIN: synthGBBill, Maturity: day.AddDate(0, 0, 50).Format(time.DateOnly)},
			{ConID: 904, Currency: "CAD", Class: rpc.BondClassUnresolved, Reason: "contract details unavailable"},
		},
	}
	holdings, unclassified := cashSweepClassify(bucket, pos)
	if len(holdings["USD"]) != 1 || holdings["USD"][0].Instrument != policyfiles.SweepUSTBill || holdings["USD"][0].FaceValue != 5000 ||
		bondline.DaysLeft(day, holdings["USD"][0].Maturity) != 35 {
		t.Fatalf("USD holdings = %+v", holdings["USD"])
	}
	if len(holdings["EUR"]) != 1 || holdings["EUR"][0].Instrument != policyfiles.SweepDEBubill || holdings["EUR"][0].FaceValue != 20000 {
		t.Fatalf("EUR holdings = %+v", holdings["EUR"])
	}
	if len(unclassified) != 1 || unclassified["CAD"] == "" {
		t.Fatalf("unclassified = %v", unclassified)
	}
	// The classified bills feed the rungs and the redemption; the unresolved
	// CAD row stops only CAD.
	in := cashSweepTestInput(map[string]float64{"USD": 3000, "EUR": 20000, "CAD": 20000})
	in.Holdings, in.Unclassified = holdings, unclassified
	plan := cashSweepPlanFor(cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9), in, now)
	if usd := cashSweepCurrencyOf(t, plan, "USD"); usd.side != rpc.CashSweepSideRedeem || usd.holding.Row.ConID != 901 {
		t.Fatalf("USD = %+v", usd.status)
	}
	if cad := cashSweepCurrencyOf(t, plan, "CAD"); cad.status.State != rpc.CashSweepStateEquivalentsUnclassified {
		t.Fatalf("CAD = %+v", cad.status)
	}
}

// Malformed broker dates cannot be repaired by public dates, even when an exact
// fresh public match exists; the held exposure must remain explicitly unknown.
func TestCashSweepHeldBillMissingMaturityBlocksCurrency(t *testing.T) {
	now := cashSweepTestNow()
	for _, raw := range []string{"2026-11", "2026-02-30"} {
		t.Run(nonEmptyString(raw, "omitted"), func(t *testing.T) {
			line := bondline.LineForTest(8401, synthCUSIP35, "USD", bondline.Day(now).AddDate(0, 0, 35))
			line.Maturity = raw
			s := &Server{}
			s.accounts.cashSweepB.dir = bondline.NewDirectory(bondline.FetchForTest(func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
				return []ibkrlib.BondContractDetails{line}, nil
			}), nil, nil)
			// A fresh public date must not overwrite malformed broker evidence.
			s.accounts.cashSweepB.universe = &billUniverse{record: treasuryBillUniverseRecord{FetchedAt: now.Add(-time.Hour), Bills: usBillSource(now).bills}}
			rows := []rpc.PositionView{{Symbol: "SYNTH", SecType: "BILL", ConID: 8401, Currency: "USD", Quantity: 5, MarketValue: 4975}}
			pos := &rpc.PositionsResult{Stocks: rows, Bonds: s.classifyBondPositions(context.Background(), rows, now)}
			if len(pos.Bonds) != 1 || pos.Bonds[0].Class != rpc.BondClassUnresolved || pos.Bonds[0].Maturity != "" {
				t.Fatalf("held broker projection = %+v", pos.Bonds)
			}
			holdings, blocked := cashSweepClassify(&policyfiles.CashSweep{Enabled: true}, pos)
			if len(holdings["USD"]) != 0 || blocked["USD"] == "" || len(blocked) != 1 {
				t.Fatalf("held bill disappeared: holdings=%v unclassified=%v", holdings, blocked)
			}
			in := cashSweepTestInput(map[string]float64{"USD": 60000, "EUR": 60000})
			in.Holdings, in.Unclassified = holdings, blocked
			plan := cashSweepPlanFor(cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9), in, now)
			if cp := cashSweepCurrencyOf(t, plan, "USD"); cp.side != "" || cp.status.State != rpc.CashSweepStateEquivalentsUnclassified {
				t.Fatalf("USD planner admitted unknown held maturity: %+v", cp.status)
			}
		})
	}
	// A preclassified invalid date must also fail closed even when it does
	// not pass through the broker-date parser in this process.
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{SecType: "BILL", ConID: 8401, Currency: "USD", Quantity: 5}},
		Bonds: []rpc.PositionBond{{ConID: 8401, Currency: "USD", Class: rpc.BondClassBill, CUSIP: synthCUSIP35, Maturity: "2026-11"}}}
	if _, blocked := cashSweepClassify(&policyfiles.CashSweep{Enabled: true}, pos); blocked["USD"] == "" {
		t.Fatal("an invalid retained maturity read as zero exposure")
	}
}

// USD: the issued bill maturing nearest the rung's target inside the window
// is resolved by CUSIP and quoted; the row names it.
func TestCashSweepResolvesNearestUSBill(t *testing.T) {
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	src := usBillSource(cashSweepTestNow())
	_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), src)
	usd := got["USD"]
	// Rung 1 targets 28 days: the 20-day bill is under the window and the
	// unissued one is skipped, so the 35-day bill is nearest.
	if usd.side != rpc.CashSweepSideInvest || usd.bill == nil || usd.bill.CUSIP != synthCUSIP35 || usd.bill.DaysToMaturity != 35 ||
		usd.bill.Source != rpc.CashSweepBillSourceTreasuryDirect || usd.bill.PriceSource != "ask" || *usd.bill.Price != 99.6 || !usd.bill.QuoteFresh ||
		usd.bill.MaturitySource != rpc.CashSweepMaturitySourceBrokerTreasuryDirect || !usd.bill.MaturitySourceAsOf.Equal(src.at) ||
		usd.bill.QuantityUnit != rpc.BondQuantityUnitFace1000 || usd.bill.PriceConvention != rpc.BondPriceConventionPer100 {
		t.Fatalf("USD bill = %+v (%s)", usd.bill, usd.status.Reason)
	}
	if usd.status.Bill == nil || usd.status.Bill.CUSIP != synthCUSIP35 || !strings.Contains(usd.status.Reason, "CUSIP "+synthCUSIP35) {
		t.Fatalf("status = %+v", usd.status)
	}
	// Every candidate in the window is confirmed and quoted, nearest the
	// rung first, so the best net can be bought; with no cash rate here the
	// nearest stands.
	if len(src.asked) == 0 || src.asked[0] != "CUSIP:"+synthCUSIP35+":USD" {
		t.Fatalf("asked = %v", src.asked)
	}
	// A US bill is asked as BILL only, and the row records it resolved so.
	if got := src.askedTypes[synthCUSIP35]; !slices.Equal(got, []string{"BILL"}) || usd.bill.SecType != "BILL" {
		t.Fatalf("asked types = %v, bill sec_type %q", got, usd.bill.SecType)
	}
	now := cashSweepTestNow()
	plan := cashSweepPlan{status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Shadow: true}}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, usd)
	if row.Contract.ConID != usd.bill.ConID || row.Contract.SecType != "BILL" || row.Contract.Currency != "USD" || row.CashSweep.Bill == nil ||
		row.CashSweep.Bill.CUSIP != synthCUSIP35 || row.CashSweep.Instrument != policyfiles.SweepUSTBill {
		t.Fatalf("row = %+v / %+v", row.Contract, row.CashSweep)
	}
	var codes []string
	for _, b := range row.Blockers {
		codes = append(codes, b.Code)
	}
	if !slices.Equal(codes, []string{"shadow_mode"}) {
		t.Fatalf("codes = %v", codes)
	}
	// Free 55,000 USD at 99.6 buys 55 bills of 1,000 face, on the line's
	// grid, bound to the bill by its key.
	if row.Quantity != 55 || row.MaxQuantity != 55 || row.CashSweep.QuantityUnit != rpc.BondQuantityUnitFace1000 || row.CashSweep.FaceValue != 55000 ||
		math.Abs(row.CashSweep.EstimatedCost-54780) > 1e-6 || row.Key != cashSweepKey("USD", rpc.CashSweepSideInvest, policyfiles.SweepUSTBill, usd.bill.ConID) ||
		row.CashSweep.Session == nil || row.CashSweep.Session.Source != rpc.BondSessionSourceLiquidHours || row.CashSweep.Bill.MinTick == nil {
		t.Fatalf("sized row = %d/%d %+v", row.Quantity, row.MaxQuantity, row.CashSweep)
	}
	if _, ok := cashSweepOpenException(row); !ok {
		t.Fatalf("a resolved bill left the typed exception: %+v", row.CashSweep)
	}
	if !slices.ContainsFunc(row.Details, func(d string) bool {
		return strings.Contains(d, "CUSIP "+synthCUSIP35) && strings.Contains(d, "99.6000")
	}) {
		t.Fatalf("details = %v", row.Details)
	}
	// A cloned snapshot does not share the bill.
	copied := rpc.CloneProposalCashSweep(row.CashSweep)
	*copied.Bill.Price = -1
	if *row.CashSweep.Bill.Price == -1 {
		t.Fatal("the row's bill is shared by its clone")
	}
}

func TestCashSweepUSMaturityUsesExactPublicEvidenceWithoutChangingBrokerDate(t *testing.T) {
	now := cashSweepTestNow()
	src := usBillSource(now)
	src.bills = src.bills[1:2]
	src.byID[synthCUSIP35][0].Maturity, src.byID[synthCUSIP35][0].IssueDate = "", ""
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), src)
	usd := got["USD"]
	if usd.side != rpc.CashSweepSideInvest || usd.bill == nil || usd.bill.CUSIP != synthCUSIP35 || usd.bill.Maturity != src.bills[0].MaturityDate ||
		usd.bill.MaturitySource != rpc.CashSweepMaturitySourceTreasuryDirect || !usd.bill.MaturitySourceAsOf.Equal(src.at) {
		t.Fatalf("public maturity evidence = %+v / %+v", usd.status, usd.bill)
	}
	if src.byID[synthCUSIP35][0].Maturity != "" || src.byID[synthCUSIP35][0].IssueDate != "" {
		t.Fatal("public evidence overwrote raw broker dates")
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashSweepPlan{}, usd)
	if !slices.ContainsFunc(row.Details, func(s string) bool {
		return strings.Contains(s, "maturity from TreasuryDirect") && strings.Contains(s, "broker omitted") && strings.Contains(s, src.at.UTC().Format(time.RFC3339))
	}) {
		t.Fatalf("owner details hid public provenance: %v", row.Details)
	}
	encoded, err := json.Marshal(row.CashSweep.Bill)
	if err != nil || !strings.Contains(string(encoded), `"maturity_source":"treasurydirect"`) || !strings.Contains(string(encoded), `"maturity_source_as_of":`) {
		t.Fatalf("wire provenance = %s / %v", encoded, err)
	}
}

func TestCashSweepUSMaturityFallbackRefusesUnverifiedEvidence(t *testing.T) {
	now := cashSweepTestNow()
	for _, tc := range []struct {
		name   string
		change func(*fakeBillSource)
	}{
		{"contradictory maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].Maturity = bondline.Day(now).AddDate(0, 0, 36).Format("20060102")
		}},
		{"malformed maturity", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Maturity = "2026-11" }},
		{"malformed broker issue", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].IssueDate = "2026-11" }},
		{"future broker issue", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = bondline.Day(now).AddDate(0, 0, 1).Format("20060102")
		}},
		{"broker issue on maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = bondline.Day(now).AddDate(0, 0, 35).Format("20060102")
		}},
		{"broker issue after maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = bondline.Day(now).AddDate(0, 0, 36).Format("20060102")
		}},
		{"conflicting raw CUSIP", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].CUSIPField = synthCUSIP60 }},
		{"conflicting US ISIN", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecIDs["ISIN"] = "US912797ZY61" }},
		{"contradictory same contract line", func(s *fakeBillSource) {
			line := s.byID[synthCUSIP35][0]
			line.Maturity = bondline.Day(now).AddDate(0, 0, 36).Format("20060102")
			s.byID[synthCUSIP35] = append(s.byID[synthCUSIP35], line)
		}},
		{"contradictory same contract currency", func(s *fakeBillSource) {
			line := s.byID[synthCUSIP35][0]
			line.Currency = "EUR"
			s.byID[synthCUSIP35] = append(s.byID[synthCUSIP35], line)
		}},
		{"wrong CUSIP", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].SecIDs["CUSIP"], s.byID[synthCUSIP35][0].CUSIPField = synthCUSIP60, synthCUSIP60
		}},
		{"missing CUSIP", func(s *fakeBillSource) {
			delete(s.byID[synthCUSIP35][0].SecIDs, "CUSIP")
			s.byID[synthCUSIP35][0].CUSIPField = ""
		}},
		{"wrong security type", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecType = "BOND" }},
		{"missing security type", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecType = "" }},
		{"wrong currency", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Currency = "EUR" }},
		{"nonzero coupon", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Coupon = 1 }},
		{"nonfinite coupon", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Coupon = math.NaN() }},
		{"missing grid", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].MinSize = 0 }},
		{"stale public source", func(s *fakeBillSource) { s.at = now.Add(-treasuryBillUniverseMaxAge - time.Nanosecond) }},
		{"undated public source", func(s *fakeBillSource) { s.at = time.Time{} }},
		{"future public receipt", func(s *fakeBillSource) { s.at = now.Add(time.Second) }},
		{"unissued bill", func(s *fakeBillSource) {
			s.bills[0].IssueDate = bondline.Day(now).AddDate(0, 0, 1).Format(time.DateOnly)
		}},
		{"before maturity window", func(s *fakeBillSource) {
			s.bills[0].MaturityDate = bondline.Day(now).AddDate(0, 0, 27).Format(time.DateOnly)
		}},
		{"after maturity window", func(s *fakeBillSource) {
			s.bills[0].MaturityDate = bondline.Day(now).AddDate(0, 0, 92).Format(time.DateOnly)
		}},
		{"invalid public CUSIP", func(s *fakeBillSource) { s.bills[0].CUSIP = "912797ZZ0" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := usBillSource(now)
			src.bills = src.bills[1:2]
			src.byID[synthCUSIP35][0].Maturity = ""
			tc.change(src)
			policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
			_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), src)
			usd := got["USD"]
			if usd.side != "" || usd.bill != nil || usd.status.Bill != nil || usd.status.State != rpc.CashSweepStateInstrumentUnresolved && usd.status.State != rpc.CashSweepStateUniverseUnavailable {
				t.Fatalf("unverified evidence produced a row: %+v / %+v", usd.status, usd.bill)
			}
		})
	}
}

func TestCashSweepUSMaturityAllowsIssuedReopeningAndMatchingChannels(t *testing.T) {
	now := cashSweepTestNow()
	src := usBillSource(now)
	src.bills = src.bills[1:2]
	line := &src.byID[synthCUSIP35][0]
	line.Maturity = ""
	// A reopening date differs from the public list's earliest issue, but
	// is already issued and before maturity. Neither date is rewritten.
	line.IssueDate = bondline.Day(now).Format("20060102")
	line.SecIDs["ISIN"] = "US912797ZZ37"
	line.CUSIPField = "US912797ZZ37"
	line.Symbol = "non-identifier display text"
	matching := *line
	matching.Maturity = bondline.Day(now).AddDate(0, 0, 35).Format("20060102")
	src.byID[synthCUSIP35] = append(src.byID[synthCUSIP35], matching)
	_, got := planAndResolve(t, cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9), cashSweepTestInput(map[string]float64{"USD": 60000}), src)
	if b := got["USD"].bill; b == nil || b.MaturitySource != rpc.CashSweepMaturitySourceBrokerTreasuryDirect {
		t.Fatalf("matching reopening refused or broker match hidden: %+v", got["USD"].status)
	}
	if src.byID[synthCUSIP35][0].Maturity != "" || src.byID[synthCUSIP35][0].IssueDate != bondline.Day(now).Format("20060102") {
		t.Fatal("public verification changed the raw broker dates")
	}
}

func TestCashSweepRevisionBindsBillAuthorityAndUnitsWithoutReceiptChurn(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	src := usBillSource(now)
	_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), src)
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashSweepPlan{}, got["USD"])
	revision := func(p rpc.TradeProposal) string {
		return proposalRevision(rpc.Fingerprint{Key: "synthetic-policy"}, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}, []rpc.TradeProposal{p})
	}
	before := revision(row)
	for name, change := range map[string]func(*rpc.TradeProposal){
		"maturity": func(p *rpc.TradeProposal) { p.CashSweep.Bill.Maturity = now.AddDate(0, 0, 36).Format(time.DateOnly) },
		"maturity source": func(p *rpc.TradeProposal) {
			p.CashSweep.Bill.MaturitySource = rpc.CashSweepMaturitySourceTreasuryDirect
		},
		"CUSIP":           func(p *rpc.TradeProposal) { p.CashSweep.Bill.CUSIP = synthCUSIP60 },
		"ISIN":            func(p *rpc.TradeProposal) { p.CashSweep.Bill.ISIN = "US912797ZY69" },
		"broker type":     func(p *rpc.TradeProposal) { p.Contract.SecType = "BOND" },
		"broker identity": func(p *rpc.TradeProposal) { p.Contract.ConID++ },
		"broker currency": func(p *rpc.TradeProposal) { p.Contract.Currency = "EUR" },
		"route":           func(p *rpc.TradeProposal) { p.Contract.Exchange = "SYNTH" },
		"action":          func(p *rpc.TradeProposal) { p.Action = rpc.OrderActionSell },
		"currency":        func(p *rpc.TradeProposal) { p.CashSweep.Currency = "EUR" },
		"instrument":      func(p *rpc.TradeProposal) { p.CashSweep.Instrument = policyfiles.SweepDEBubill },
		"quantity unit":   func(p *rpc.TradeProposal) { p.CashSweep.QuantityUnit = rpc.BondQuantityUnitFace1 },
		"face value":      func(p *rpc.TradeProposal) { p.CashSweep.FaceValue /= 1000 },
		"bill unit":       func(p *rpc.TradeProposal) { p.CashSweep.Bill.QuantityUnit = rpc.BondQuantityUnitFace1 },
		"bill identity":   func(p *rpc.TradeProposal) { p.CashSweep.Bill.ConID++ },
		"bill type":       func(p *rpc.TradeProposal) { p.CashSweep.Bill.SecType = "BOND" },
		"price unit":      func(p *rpc.TradeProposal) { p.CashSweep.Bill.PriceConvention = rpc.BondPriceConventionPerShare },
	} {
		t.Run(name, func(t *testing.T) {
			changed := row
			changed.CashSweep = rpc.CloneProposalCashSweep(row.CashSweep)
			change(&changed)
			if revision(changed) == before {
				t.Fatal("changed reviewed bill terms reused the revision")
			}
		})
	}
	refreshed := row
	refreshed.CashSweep = rpc.CloneProposalCashSweep(row.CashSweep)
	refreshed.CashSweep.Bill.MaturitySourceAsOf = now.Add(time.Hour)
	refreshed.CashSweep.Bill.DaysToMaturity--
	*refreshed.CashSweep.Bill.Price += 0.01
	if revision(refreshed) != before {
		t.Fatal("routine receipt, mark, or countdown refresh changed review identity")
	}
	stop := row
	stop.Bucket, stop.CashSweep = rpc.TradeProposalBucketTrailingStop, nil
	legacy := revision(stop)
	stop.CashSweep = rpc.CloneProposalCashSweep(row.CashSweep)
	if revision(stop) != legacy {
		t.Fatal("non-sweep review identity changed")
	}
}

// A candidate whose broker maturity differs from the list, or whose quote
// carries no price, is skipped with evidence; a stale quote keeps the row
// and adds fresh_bill_quote_required; nothing confirmed reads
// instrument_unresolved; no list reads universe_unavailable.
func TestCashSweepBillResolutionFailsClosed(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := func() cashSweepInput { return cashSweepTestInput(map[string]float64{"USD": 60000}) }

	src := usBillSource(now)
	src.byID[synthCUSIP35][0].Maturity = bondline.Day(now).AddDate(0, 0, 36).Format("20060102")
	_, got := planAndResolve(t, policy, in(), src)
	if b := got["USD"].bill; b == nil || b.CUSIP != synthCUSIP60 {
		t.Fatalf("maturity mismatch did not move to the next bill: %+v", got["USD"].status)
	}

	src = usBillSource(now)
	stale := bondline.QuoteForTest(99.6)
	stale.Fresh, stale.DataType, stale.StaleReason = false, "frozen", "the bid or ask is frozen, not live"
	src.quotes[7101] = stale
	_, got = planAndResolve(t, policy, in(), src)
	usd := got["USD"]
	if usd.bill == nil || usd.bill.QuoteFresh {
		t.Fatalf("stale quote = %+v", usd.status)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashSweepPlan{status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeActive}}, usd)
	if !slices.ContainsFunc(row.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == rpc.CashSweepBlockerFreshQuote }) {
		t.Fatalf("stale quote row blockers = %+v", row.Blockers)
	}

	src = usBillSource(now)
	for id := range src.quotes {
		delete(src.quotes, id)
	}
	src.lineErr = map[string]error{synthCUSIP60: ibkrlib.ErrContractNoDefinition}
	_, got = planAndResolve(t, policy, in(), src)
	usd = got["USD"]
	if usd.side != "" || usd.bill != nil || usd.status.State != rpc.CashSweepStateInstrumentUnresolved || len(usd.status.Evidence) != 3 ||
		!strings.Contains(strings.Join(usd.status.Evidence, "\n"), "IBKR lists no such bond line") || usd.status.Free == nil {
		t.Fatalf("unresolved = %+v", usd.status)
	}

	src = usBillSource(now)
	src.reason = "TreasuryDirect's bill list is unreachable: HTTP 503"
	_, got = planAndResolve(t, policy, in(), src)
	if usd := got["USD"]; usd.side != "" || usd.status.State != rpc.CashSweepStateUniverseUnavailable || !strings.Contains(usd.status.Reason, "HTTP 503") {
		t.Fatalf("universe unavailable = %+v", usd.status)
	}

	// No source at all (no gateway): unresolved, never a row.
	_, got = planAndResolve(t, policy, in(), nil)
	if usd := got["USD"]; usd.side != "" || usd.status.State != rpc.CashSweepStateInstrumentUnresolved {
		t.Fatalf("no source = %+v", usd.status)
	}
}

// EUR: the owner's listed ISINs are the universe; empty reads
// universe_unavailable; a listed bill outside the window is evidence; the
// nearest confirmed bill of a declared instrument is named.
func TestCashSweepResolvesListedEURBills(t *testing.T) {
	now := cashSweepTestNow()
	day := bondline.Day(now)
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := func() cashSweepInput { return cashSweepTestInput(map[string]float64{"EUR": 60000}) }

	_, got := planAndResolve(t, policy, in(), &fakeBillSource{})
	if eur := got["EUR"]; eur.status.State != rpc.CashSweepStateUniverseUnavailable || !strings.Contains(eur.status.Reason, "isins") {
		t.Fatalf("no isins = %+v", eur.status)
	}

	setSweepCcy(policy.Cash.Sweep, "EUR", func(c *policyfiles.SweepCurrency) {
		c.ISINs = []string{synthDEBill2, synthFRBill, synthDEBill}
	})
	src := &fakeBillSource{byID: map[string][]ibkrlib.BondContractDetails{
		synthDEBill2: {bondline.LineForTest(7201, synthDEBill2, "EUR", day.AddDate(0, 0, 300))},
		synthFRBill:  {bondline.LineForTest(7202, synthFRBill, "EUR", day.AddDate(0, 0, 60))},
		synthDEBill:  {bondline.LineForTest(7203, synthDEBill, "EUR", day.AddDate(0, 0, 100))},
	}, quotes: map[int]rpc.BondQuote{7202: bondline.QuoteForTest(99.7), 7203: bondline.QuoteForTest(99.4)}}
	_, got = planAndResolve(t, policy, in(), src)
	eur := got["EUR"]
	// Rung 1 targets 28 days: the French 60-day bill is nearest; the 300-day
	// German bill is outside 28–182.
	if eur.bill == nil || eur.bill.ISIN != synthFRBill || eur.bill.Instrument != policyfiles.SweepFRBTF || eur.bill.Source != rpc.CashSweepBillSourcePolicyISINs ||
		eur.bill.QuantityUnit != rpc.BondQuantityUnitFace1000 {
		t.Fatalf("EUR bill = %+v (%s)", eur.bill, eur.status.Reason)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashSweepPlan{status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Shadow: true}}, eur)
	if row.CashSweep.Instrument != policyfiles.SweepFRBTF || row.Key != cashSweepKey("EUR", rpc.CashSweepSideInvest, policyfiles.SweepDEBubill, 7202) ||
		row.Quantity != 55 || row.CashSweep.QuantityUnit != rpc.BondQuantityUnitFace1000 {
		t.Fatalf("row instrument %s key %s", row.CashSweep.Instrument, row.Key)
	}
	if _, ok := cashSweepOpenException(row); !ok {
		t.Fatal("a French bill for EUR left the typed exception")
	}

	// Every listed bill outside the window or unresolvable: evidence per ISIN.
	src.byID[synthFRBill] = []ibkrlib.BondContractDetails{bondline.LineForTest(7202, synthFRBill, "EUR", day.AddDate(0, 0, 10))}
	src.lineErr = map[string]error{synthDEBill: bondline.ErrLookupPending}
	_, got = planAndResolve(t, policy, in(), src)
	eur = got["EUR"]
	if eur.status.State != rpc.CashSweepStateInstrumentUnresolved || len(eur.status.Evidence) != 3 ||
		!strings.Contains(strings.Join(eur.status.Evidence, "\n"), "outside 28–182 days") || !strings.Contains(strings.Join(eur.status.Evidence, "\n"), "still running") {
		t.Fatalf("EUR unresolved = %+v", eur.status)
	}
}

// TreasuryDirect's list: bills with a CUSIP, issue and maturity date; a
// reopened CUSIP counts once; an announced record without a maturity and a
// note are skipped.
func TestParseTreasuryDirectBills(t *testing.T) {
	body := `[
{"cusip":"912797ZZ3","issueDate":"2026-09-03T00:00:00","maturityDate":"2026-11-05T00:00:00","securityType":"Bill","securityTerm":"8-Week"},
{"cusip":"912797ZZ3","issueDate":"2026-10-01T00:00:00","maturityDate":"2026-11-05T00:00:00","securityType":"Bill","securityTerm":"5-Week"},
{"cusip":"912797ZY6","issueDate":"2026-10-08T00:00:00","maturityDate":"","securityType":"Bill","securityTerm":"6-Week"},
{"cusip":"91282CZZ7","issueDate":"2026-09-30T00:00:00","maturityDate":"2028-09-30T00:00:00","securityType":"Note","securityTerm":"2-Year"},
{"cusip":"912797ZX9","issueDate":"2026-09-10T00:00:00","maturityDate":"2027-03-11T00:00:00","securityType":"Bill","securityTerm":"26-Week"},
{"cusip":"912797ZX8","issueDate":"2026-09-10T00:00:00","maturityDate":"2027-03-11T00:00:00","securityType":"Bill","securityTerm":"26-Week"}
]`
	bills, err := parseTreasuryDirectBills(strings.NewReader(body))
	if err != nil || len(bills) != 2 || bills[0].CUSIP != synthCUSIP35 || bills[0].IssueDate != "2026-09-03" || bills[0].MaturityDate != "2026-11-05" ||
		bills[1].CUSIP != synthCUSIP90 || bills[1].MaturityDate != "2027-03-11" {
		t.Fatalf("bills = %+v err %v", bills, err)
	}
	if _, err := parseTreasuryDirectBills(strings.NewReader(`[]`)); err == nil {
		t.Fatal("an empty list parsed")
	}
	if _, err := parseTreasuryDirectBills(strings.NewReader(`{"error":"x"}`)); err == nil {
		t.Fatal("an object parsed")
	}
}

// The list refreshes once a day, serves up to two days, retries a failure
// after 15 minutes, and a failure with nothing to serve reads unreachable.
func TestTreasuryBillUniverseAging(t *testing.T) {
	now := cashSweepTestNow()
	fetches := 0
	fail := errors.New("HTTP 503")
	var next error
	u := &billUniverse{fetch: func(context.Context) ([]treasuryBill, error) {
		fetches++
		if next != nil {
			return nil, next
		}
		return []treasuryBill{{CUSIP: synthCUSIP35, IssueDate: "2026-09-03", MaturityDate: "2026-11-05"}}, nil
	}}
	if _, _, reason := u.snapshot(now); !strings.Contains(reason, "not been read") || !u.due(now) {
		t.Fatalf("cold universe = %q due %v", reason, u.due(now))
	}
	next = fail
	if err := u.refresh(context.Background(), now, nil); err == nil {
		t.Fatal("a failed read succeeded")
	}
	if _, _, reason := u.snapshot(now); !strings.Contains(reason, "unreachable: HTTP 503") || u.due(now.Add(10*time.Minute)) || !u.due(now.Add(15*time.Minute)) {
		t.Fatalf("after failure = %q", reason)
	}
	next = nil
	var persisted treasuryBillUniverseRecord
	if err := u.refresh(context.Background(), now, func(_ context.Context, rec treasuryBillUniverseRecord) error { persisted = rec; return nil }); err != nil {
		t.Fatal(err)
	}
	if bills, at, reason := u.snapshot(now.Add(47 * time.Hour)); reason != "" || len(bills) != 1 || !at.Equal(now) || len(persisted.Bills) != 1 {
		t.Fatalf("served = %v %v %q persisted %+v", bills, at, reason, persisted)
	}
	if u.due(now.Add(23*time.Hour)) || !u.due(now.Add(25*time.Hour)) {
		t.Fatal("refresh cadence is not daily")
	}
	if _, _, reason := u.snapshot(now.Add(49 * time.Hour)); !strings.Contains(reason, "more than two days ago") {
		t.Fatalf("stale list = %q", reason)
	}
	if fetches != 2 {
		t.Fatalf("fetches = %d", fetches)
	}
}

// Held BOND rows are classified bill or bond by their contract details;
// a row the gateway cannot describe is unresolved and says why.
func TestClassifyBondPositions(t *testing.T) {
	now := cashSweepTestNow()
	day := bondline.Day(now)
	coupon := bondline.LineForTest(7402, "91282CZZ7", "USD", day.AddDate(0, 0, 200))
	coupon.Coupon = 4.25
	coupon.IssueDate = day.AddDate(-2, 0, 0).Format("20060102")
	lines := map[int]ibkrlib.BondContractDetails{
		7401: bondline.LineForTest(7401, synthCUSIP35, "USD", day.AddDate(0, 0, 35)),
		7402: coupon,
		7403: bondline.LineForTest(7403, synthDEBill, "EUR", day.AddDate(0, 0, 100)),
	}
	s := &Server{}
	s.accounts.cashSweepB.dir = bondline.NewDirectory(bondline.FetchForTest(func(_ context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
		if line, ok := lines[r.ConID]; ok {
			return []ibkrlib.BondContractDetails{line}, nil
		}
		return nil, ibkrlib.ErrBondContractNotFound
	}), nil, nil)
	rows := []rpc.PositionView{
		{Symbol: "SYNTH", SecType: "STK", ConID: 1, Currency: "USD", Quantity: 10},
		{Symbol: "SYNTHB", SecType: "BOND", ConID: 7401, Currency: "USD", Quantity: 5, Mark: 99.5, MarketValue: 4975},
		{Symbol: "SYNTHN", SecType: "BOND", ConID: 7402, Currency: "USD", Quantity: 3, MarketValue: 3000},
		{Symbol: "SYNTHD", SecType: "BOND", ConID: 7403, Currency: "EUR", Quantity: 20000, MarketValue: 19800},
		{Symbol: "SYNTHX", SecType: "BOND", ConID: 7404, Currency: "CAD", Quantity: 1000, MarketValue: 990},
		{Symbol: "SYNTHY", SecType: "BOND", Currency: "CAD", Quantity: 1000},
	}
	got := s.classifyBondPositions(context.Background(), rows, now)
	if len(got) != 5 {
		t.Fatalf("bonds = %+v", got)
	}
	byCon := map[int]rpc.PositionBond{}
	for _, b := range got {
		byCon[b.ConID] = b
	}
	if b := byCon[7401]; b.Class != rpc.BondClassBill || b.CUSIP != synthCUSIP35 || b.Maturity != day.AddDate(0, 0, 35).Format(time.DateOnly) || *b.DaysToMaturity != 35 || b.MarketValue != 4975 {
		t.Fatalf("US bill = %+v", b)
	}
	if b := byCon[7402]; b.Class != rpc.BondClassBond || *b.Coupon != 4.25 {
		t.Fatalf("coupon bond = %+v", b)
	}
	if b := byCon[7403]; b.Class != rpc.BondClassBill || b.ISIN != synthDEBill || b.Currency != "EUR" {
		t.Fatalf("DE bill = %+v", b)
	}
	if b := byCon[7404]; b.Class != rpc.BondClassUnresolved || !strings.Contains(b.Reason, "no such bond line") {
		t.Fatalf("unknown = %+v", b)
	}
	if b := byCon[0]; b.Class != rpc.BondClassUnresolved || !strings.Contains(b.Reason, "contract id") {
		t.Fatalf("no conid = %+v", b)
	}
	if s.classifyBondPositions(context.Background(), rows[:1], now) != nil {
		t.Fatal("a book without bonds grew a bonds section")
	}
}

// The ledger's SettledCash reaches the account result per currency and the
// sweep's ledger; an absent field stays nil.
func TestLedgerSettledCashReachesTheSweep(t *testing.T) {
	res := &rpc.AccountResult{BaseCurrency: "EUR", CurrencyExposure: []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 6000}, {Currency: "GBP", CashCcy: 5}}}
	annotateLedgerCash(res, map[string]broker.CurrencyLedger{
		"USD": {CashBalance: 6000, SettledCash: 5500, SettledCashObserved: true, ExchangeRate: 0.9},
		"GBP": {CashBalance: 5, ExchangeRate: 1.1},
		"EUR": {CashBalance: 8000, SettledCash: 7000, SettledCashObserved: true, NetLiquidationByCurrency: 9000, ExchangeRate: 1},
	}, map[string]string{"$LEDGER:CashBalance_USD": "6000", "$LEDGER:CashBalance_GBP": "5", "$LEDGER:CashBalance_EUR": "8000"})
	if s := res.CurrencyExposure[0].SettledCashCcy; s == nil || *s != 5500 {
		t.Fatalf("USD settled = %v", s)
	}
	if res.CurrencyExposure[1].SettledCashCcy != nil || res.BaseCurrencyLedger == nil || *res.BaseCurrencyLedger.SettledCashCcy != 7000 {
		t.Fatalf("GBP %v base %+v", res.CurrencyExposure[1].SettledCashCcy, res.BaseCurrencyLedger)
	}
	res.AccountID = "DU1234567"
	res.Authority = &rpc.AccountDataAuthority{Scope: rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}, Availability: rpc.AccountDataAvailable,
		Freshness: rpc.AccountDataFreshnessCurrent, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}}
	_, ledger, reason := cashSweepLedger(res)
	if reason != "" || ledger["USD"].Settled == nil || *ledger["USD"].Settled != 5500 || ledger["GBP"].Settled != nil || *ledger["EUR"].Settled != 7000 {
		t.Fatalf("sweep ledger = %+v %q", ledger, reason)
	}
}

// The engine reads the test override when one is set, else the server's own
// source, else none.
func TestCashSweepBillSourceSelection(t *testing.T) {
	if (&proposalEngine{}).cashSweepBillSourceFor() != nil {
		t.Fatal("an engine without a server has a bill source")
	}
	s := &Server{}
	if _, ok := (&proposalEngine{server: s}).cashSweepBillSourceFor().(serverBillSource); !ok {
		t.Fatal("the server's own source is not the default")
	}
	fake := &fakeBillSource{}
	s.accounts.cashSweepB.source = fake
	if got := (&proposalEngine{server: s}).cashSweepBillSourceFor(); got != cashSweepBillSource(fake) {
		t.Fatal("the override is ignored")
	}
	// The server's own source reads an unread list as unavailable and asks
	// the refresher to run.
	src := serverBillSource{s: &Server{}}
	if _, _, reason := src.usBills(cashSweepTestNow()); !strings.Contains(reason, "not been read") {
		t.Fatalf("unread list = %q", reason)
	}
}

// The live settlement estimate never certifies itself (Known is always false
// in production), so a hold that waited for Known never held. A bill sale
// Canary's own journal shows inside the window, with the broker still
// reporting unsettled cash, holds new purchases: unverified evidence may
// hold, it may not release.
func TestCashSweepHoldsWhileABillSaleSettles(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := cashSweepTestInput(map[string]float64{"USD": 60000})
	row := in.Ledger["USD"]
	row.Settled = new(52000.0)
	in.Ledger["USD"] = row
	in.Settlement = cashSweepSettlement{Reason: "the order journal has no verified settlement dates", EquivalentSales: map[string]float64{"USD": 8000}}
	st := cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status
	if st.State != rpc.CashSweepStateHold {
		t.Fatalf("a bill sale is settling and the sweep would buy again: %+v", st)
	}
	// The hold stops a purchase, never a redemption: cash short of keep_cash
	// even counting what is pending still redeems.
	short := cashSweepTestInput(map[string]float64{"USD": 3000})
	shortRow := short.Ledger["USD"]
	shortRow.Settled = new(2000.0)
	short.Ledger["USD"] = shortRow
	short.Settlement = in.Settlement
	if st := cashSweepCurrencyOf(t, cashSweepPlanFor(policy, short, now), "USD").status; st.State == rpc.CashSweepStateHold && strings.Contains(st.Reason, "pending bill-sale") {
		t.Fatalf("the purchase hold stood in front of a redemption: %+v", st)
	}
	// Unsettled cash without a journaled bill sale (a stock sale, say) is no
	// liquidity top-up: the sweep invests settled free cash as before.
	in.Settlement.EquivalentSales = nil
	if st := cashSweepCurrencyOf(t, cashSweepPlanFor(policy, in, now), "USD").status; st.State != rpc.CashSweepStateInvest {
		t.Fatalf("unsettled cash from no bill sale held the sweep: %+v", st)
	}
}

// Each candidate passed over says why, in the order they were tried, and what
// the evidence ends on decides the state: a bill that only the order size
// rules out leaves the cash as it is, anything else leaves the instrument
// unresolved.
func TestCashSweepExplainsEveryBillPassedOver(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	resolve := func(edit func(*fakeBillSource, *cashSweepCurrencyPlan)) cashSweepCurrencyPlan {
		t.Helper()
		plan := cashSweepPlanFor(policy, cashSweepTestInput(map[string]float64{"USD": 60000}), now)
		src := usBillSource(now)
		src.quoteErr = map[int]error{}
		for i := range plan.currencies {
			if plan.currencies[i].status.Currency == "USD" {
				cp := &plan.currencies[i]
				edit(src, cp)
				cashSweepResolveCurrency(t.Context(), src, policy.Cash.Sweep.ForCurrency("USD"), cp, plan.feeRates, now)
				return *cp
			}
		}
		t.Fatal("no USD plan")
		return cashSweepCurrencyPlan{}
	}
	unquoted := resolve(func(src *fakeBillSource, _ *cashSweepCurrencyPlan) {
		for conID := range src.quotes {
			src.quoteErr[conID] = bondline.ErrLookupPending
		}
	})
	if unquoted.status.State != rpc.CashSweepStateInstrumentUnresolved || unquoted.side != "" || unquoted.bill != nil || len(unquoted.status.Evidence) == 0 {
		t.Fatalf("no quote: %+v", unquoted.status)
	}
	for _, line := range unquoted.status.Evidence {
		if !strings.Contains(line, ": quote ") {
			t.Fatalf("evidence %q does not name the quote", line)
		}
	}
	tooSmall := resolve(func(_ *fakeBillSource, cp *cashSweepCurrencyPlan) { cp.orderAmount = 500 })
	if tooSmall.status.State != rpc.CashSweepStateHold || tooSmall.side != "" || !strings.Contains(tooSmall.status.Reason, "buys less than") || !strings.HasSuffix(tooSmall.status.Reason, ", so nothing is swept") {
		t.Fatalf("order below one bill: %+v", tooSmall.status)
	}
	bought := resolve(func(src *fakeBillSource, _ *cashSweepCurrencyPlan) {
		src.quoteErr[7101] = bondline.ErrLookupPending
	})
	if bought.status.State != rpc.CashSweepStateInvest || bought.bill == nil || bought.units <= 0 || bought.status.Evidence != nil {
		t.Fatalf("a later rung that confirms is bought, without evidence: %+v", bought.status)
	}
}
