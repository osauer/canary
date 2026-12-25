// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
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

func planAndResolve(t *testing.T, policy policyfiles.Protection, in cashplan.Input, src cashplan.BillSource) (cashplan.Plan, map[string]cashplan.CurrencyPlan) {
	t.Helper()
	now := cashSweepTestNow()
	plan := cashplan.PlanFor(policy, in, now)
	cashplan.ResolveBills(context.Background(), src, policy.Cash.Sweep, &plan, now)
	byCcy := map[string]cashplan.CurrencyPlan{}
	for i, cp := range plan.Currencies {
		if st := plan.Status.Currencies[i]; st.Currency != cp.Status.Currency || st.State != cp.Status.State || st.Reason != cp.Status.Reason ||
			!slices.Equal(st.Evidence, cp.Status.Evidence) || (st.Bill == nil) != (cp.Status.Bill == nil) {
			t.Fatalf("status and plan diverged for %s", cp.Status.Currency)
		}
		byCcy[cp.Status.Currency] = cp
	}
	return plan, byCcy
}

// Malformed broker dates cannot be repaired by public dates, even when an exact
// fresh public match exists; the held exposure must remain explicitly unknown.
func TestCashSweepHeldBillMissingMaturityBlocksCurrency(t *testing.T) {
	now := cashSweepTestNow()
	for _, raw := range []string{"2026-11", "2026-02-30"} {
		t.Run(nonEmptyString(raw, "omitted"), func(t *testing.T) {
			line := bondline.LineForTest(8401, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 35))
			line.Maturity = raw
			s := &Server{}
			s.accounts.cashSweepB.dir = bondline.NewDirectory(bondline.FetchForTest(func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
				return []ibkrlib.BondContractDetails{line}, nil
			}), nil, nil)
			// A fresh public date must not overwrite malformed broker evidence.
			s.accounts.cashSweepB.universe = bondsource.USBillsForTest(now.Add(-time.Hour), usBillSource(now).bills)
			rows := []rpc.PositionView{{Symbol: "SYNTH", SecType: "BILL", ConID: 8401, Currency: "USD", Quantity: 5, MarketValue: 4975}}
			pos := &rpc.PositionsResult{Stocks: rows, Bonds: s.classifyBondPositions(context.Background(), rows, now)}
			if len(pos.Bonds) != 1 || pos.Bonds[0].Class != rpc.BondClassUnresolved || pos.Bonds[0].Maturity != "" {
				t.Fatalf("held broker projection = %+v", pos.Bonds)
			}
			holdings, blocked := sweepHoldings(&policyfiles.CashSweep{Enabled: true}, pos)
			if len(holdings["USD"]) != 0 || blocked["USD"] == "" || len(blocked) != 1 {
				t.Fatalf("held bill disappeared: holdings=%v unclassified=%v", holdings, blocked)
			}
			in := cashSweepTestInput(map[string]float64{"USD": 60000, "EUR": 60000})
			in.Holdings, in.Unclassified = holdings, blocked
			plan := cashplan.PlanFor(cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9), in, now)
			if cp := cashSweepCurrencyOf(t, plan, "USD"); cp.Side != "" || cp.Status.State != rpc.CashSweepStateEquivalentsUnclassified {
				t.Fatalf("USD planner admitted unknown held maturity: %+v", cp.Status)
			}
		})
	}
	// A preclassified invalid date must also fail closed even when it does
	// not pass through the broker-date parser in this process.
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{SecType: "BILL", ConID: 8401, Currency: "USD", Quantity: 5}},
		Bonds: []rpc.PositionBond{{ConID: 8401, Currency: "USD", Class: rpc.BondClassBill, CUSIP: synthCUSIP35, Maturity: "2026-11"}}}
	if _, blocked := sweepHoldings(&policyfiles.CashSweep{Enabled: true}, pos); blocked["USD"] == "" {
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
	if usd.Side != rpc.CashSweepSideInvest || usd.Bill == nil || usd.Bill.CUSIP != synthCUSIP35 || usd.Bill.DaysToMaturity != 35 ||
		usd.Bill.Source != rpc.CashSweepBillSourceTreasuryDirect || usd.Bill.PriceSource != "ask" || *usd.Bill.Price != 99.6 || !usd.Bill.QuoteFresh ||
		usd.Bill.MaturitySource != rpc.CashSweepMaturitySourceBrokerTreasuryDirect || !usd.Bill.MaturitySourceAsOf.Equal(src.at) ||
		usd.Bill.QuantityUnit != rpc.BondQuantityUnitFace1000 || usd.Bill.PriceConvention != rpc.BondPriceConventionPer100 {
		t.Fatalf("USD bill = %+v (%s)", usd.Bill, usd.Status.Reason)
	}
	if usd.Status.Bill == nil || usd.Status.Bill.CUSIP != synthCUSIP35 || !strings.Contains(usd.Status.Reason, "CUSIP "+synthCUSIP35) {
		t.Fatalf("status = %+v", usd.Status)
	}
	// Every candidate in the window is confirmed and quoted, nearest the
	// rung first, so the best net can be bought; with no cash rate here the
	// nearest stands.
	if len(src.asked) == 0 || src.asked[0] != "CUSIP:"+synthCUSIP35+":USD" {
		t.Fatalf("asked = %v", src.asked)
	}
	// A US bill is asked as BILL only, and the row records it resolved so.
	if got := src.askedTypes[synthCUSIP35]; !slices.Equal(got, []string{"BILL"}) || usd.Bill.SecType != "BILL" {
		t.Fatalf("asked types = %v, bill sec_type %q", got, usd.Bill.SecType)
	}
	now := cashSweepTestNow()
	plan := cashplan.Plan{Status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Shadow: true}}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, usd)
	if row.Contract.ConID != usd.Bill.ConID || row.Contract.SecType != "BILL" || row.Contract.Currency != "USD" || row.CashSweep.Bill == nil ||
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
		math.Abs(row.CashSweep.EstimatedCost-54780) > 1e-6 || row.Key != cashSweepKey("USD", rpc.CashSweepSideInvest, policyfiles.SweepUSTBill, usd.Bill.ConID) ||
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
	if usd.Side != rpc.CashSweepSideInvest || usd.Bill == nil || usd.Bill.CUSIP != synthCUSIP35 || usd.Bill.Maturity != src.bills[0].MaturityDate ||
		usd.Bill.MaturitySource != rpc.CashSweepMaturitySourceTreasuryDirect || !usd.Bill.MaturitySourceAsOf.Equal(src.at) {
		t.Fatalf("public maturity evidence = %+v / %+v", usd.Status, usd.Bill)
	}
	if src.byID[synthCUSIP35][0].Maturity != "" || src.byID[synthCUSIP35][0].IssueDate != "" {
		t.Fatal("public evidence overwrote raw broker dates")
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashplan.Plan{}, usd)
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

func TestCashSweepRevisionBindsBillAuthorityAndUnitsWithoutReceiptChurn(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	src := usBillSource(now)
	_, got := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"USD": 60000}), src)
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashplan.Plan{}, got["USD"])
	revision := func(p rpc.TradeProposal) string {
		return proposalrow.ListRevision(rpc.Fingerprint{Key: "synthetic-policy"}, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}, []rpc.TradeProposal{p})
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
	in := func() cashplan.Input { return cashSweepTestInput(map[string]float64{"USD": 60000}) }

	src := usBillSource(now)
	src.byID[synthCUSIP35][0].Maturity = marketcal.UTCDay(now).AddDate(0, 0, 36).Format("20060102")
	_, got := planAndResolve(t, policy, in(), src)
	if b := got["USD"].Bill; b == nil || b.CUSIP != synthCUSIP60 {
		t.Fatalf("maturity mismatch did not move to the next bill: %+v", got["USD"].Status)
	}

	src = usBillSource(now)
	stale := bondline.QuoteForTest(99.6)
	stale.Fresh, stale.DataType, stale.StaleReason = false, "frozen", "the bid or ask is frozen, not live"
	src.quotes[7101] = stale
	_, got = planAndResolve(t, policy, in(), src)
	usd := got["USD"]
	if usd.Bill == nil || usd.Bill.QuoteFresh {
		t.Fatalf("stale quote = %+v", usd.Status)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashplan.Plan{Status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeActive}}, usd)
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
	if usd.Side != "" || usd.Bill != nil || usd.Status.State != rpc.CashSweepStateInstrumentUnresolved || len(usd.Status.Evidence) != 3 ||
		!strings.Contains(strings.Join(usd.Status.Evidence, "\n"), "IBKR lists no such bond line") || usd.Status.Free == nil {
		t.Fatalf("unresolved = %+v", usd.Status)
	}

	src = usBillSource(now)
	src.reason = "TreasuryDirect's bill list is unreachable: HTTP 503"
	_, got = planAndResolve(t, policy, in(), src)
	if usd := got["USD"]; usd.Side != "" || usd.Status.State != rpc.CashSweepStateUniverseUnavailable || !strings.Contains(usd.Status.Reason, "HTTP 503") {
		t.Fatalf("universe unavailable = %+v", usd.Status)
	}

	// No source at all (no gateway): unresolved, never a row.
	_, got = planAndResolve(t, policy, in(), nil)
	if usd := got["USD"]; usd.Side != "" || usd.Status.State != rpc.CashSweepStateInstrumentUnresolved {
		t.Fatalf("no source = %+v", usd.Status)
	}
}

// EUR: the owner's listed ISINs are the universe; empty reads
// universe_unavailable; a listed bill outside the window is evidence; the
// nearest confirmed bill of a declared instrument is named.
func TestCashSweepResolvesListedEURBills(t *testing.T) {
	now := cashSweepTestNow()
	day := marketcal.UTCDay(now)
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	in := func() cashplan.Input { return cashSweepTestInput(map[string]float64{"EUR": 60000}) }

	_, got := planAndResolve(t, policy, in(), &fakeBillSource{})
	if eur := got["EUR"]; eur.Status.State != rpc.CashSweepStateUniverseUnavailable || !strings.Contains(eur.Status.Reason, "isins") {
		t.Fatalf("no isins = %+v", eur.Status)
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
	if eur.Bill == nil || eur.Bill.ISIN != synthFRBill || eur.Bill.Instrument != policyfiles.SweepFRBTF || eur.Bill.Source != rpc.CashSweepBillSourcePolicyISINs ||
		eur.Bill.QuantityUnit != rpc.BondQuantityUnitFace1000 {
		t.Fatalf("EUR bill = %+v (%s)", eur.Bill, eur.Status.Reason)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, cashplan.Plan{Status: rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Shadow: true}}, eur)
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
	if eur.Status.State != rpc.CashSweepStateInstrumentUnresolved || len(eur.Status.Evidence) != 3 ||
		!strings.Contains(strings.Join(eur.Status.Evidence, "\n"), "outside 28–182 days") || !strings.Contains(strings.Join(eur.Status.Evidence, "\n"), "still running") {
		t.Fatalf("EUR unresolved = %+v", eur.Status)
	}
}

// Held BOND rows are classified bill or bond by their contract details;
// a row the gateway cannot describe is unresolved and says why.
func TestClassifyBondPositions(t *testing.T) {
	now := cashSweepTestNow()
	day := marketcal.UTCDay(now)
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
	if got := (&proposalEngine{server: s}).cashSweepBillSourceFor(); got != cashplan.BillSource(fake) {
		t.Fatal("the override is ignored")
	}
	// The server's own source reads an unread list as unavailable and asks
	// the refresher to run.
	src := serverBillSource{s: &Server{}}
	if _, _, reason := src.USBills(cashSweepTestNow()); !strings.Contains(reason, "not been read") {
		t.Fatalf("unread list = %q", reason)
	}
}
