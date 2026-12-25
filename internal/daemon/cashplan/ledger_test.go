// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestWebLedgerCannotIncreaseTWSUsableCash(t *testing.T) {
	now := time.Now().UTC()
	scope := rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}
	account := &rpc.AccountResult{BaseCurrency: "EUR", Authority: &rpc.AccountDataAuthority{Scope: scope}}
	row := rpc.CurrencyExposure{Currency: "EUR", CashObserved: true, CashCcy: 7000, ExchangeRate: 123,
		WebCash: &rpc.WebCashObservation{Currency: "EUR", Scope: scope, CashBalance: 12000, SettledCash: 10000, AsOf: now}}
	got := observeCash(row, account, now)
	if got.TradeDate != 7000 || got.Settled == nil || *got.Settled != 10000 || got.ExchangeRate != 1 {
		t.Fatalf("cash/FX bound lost: %#v", got)
	}
	row.WebCash.CashBalance = 5000
	got = observeCash(row, account, now)
	if got.TradeDate != 5000 {
		t.Fatal("ignored lower Web cash balance")
	}
	row.SettledCashCcy = new(4000.0)
	got = observeCash(row, account, now)
	if *got.Settled != 4000 {
		t.Fatal("ignored lower native settled cash")
	}
}

func TestWebCashRequiresCurrentScopeTimeAndFiniteAmounts(t *testing.T) {
	now := time.Now().UTC()
	scope := rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}
	account := &rpc.AccountResult{BaseCurrency: "EUR", Authority: &rpc.AccountDataAuthority{Scope: scope}}
	for _, mutate := range []func(*rpc.WebCashObservation){
		func(w *rpc.WebCashObservation) { w.Scope.AccountMode = "live" },
		func(w *rpc.WebCashObservation) { w.Scope.AccountID = "DU7654321" },
		func(w *rpc.WebCashObservation) { w.Currency = "USD" },
		func(w *rpc.WebCashObservation) { w.AsOf = now.Add(-2 * time.Minute) },
		func(w *rpc.WebCashObservation) { w.AsOf = now.Add(time.Second) },
	} {
		web := &rpc.WebCashObservation{Currency: "EUR", Scope: scope, CashBalance: 12000, SettledCash: 10000, AsOf: now}
		mutate(web)
		row := rpc.CurrencyExposure{Currency: "EUR", CashObserved: true, CashCcy: 7000, WebCash: web}
		got := observeCash(row, account, now)
		if got.Settled != nil || got.SettledReason == "" || got.TradeDate != 7000 {
			t.Fatalf("uncertain Web cash admitted: %#v", got)
		}
	}
}

func TestSettledCashScheduleAdmission(t *testing.T) {
	segment := settledScheduleFixture("USD", 5000, 60000)
	segment.SegmentPoints = []ibkrlib.SettledCashPoint{{Date: segment.Points[0].Date, Amount: 4000}, {Date: segment.Points[1].Date, Amount: 60000}}
	invalid := settledScheduleFixture("USD")
	invalid.Status, invalid.Reason = "invalid", "SettledCashByDate: dates do not strictly ascend"
	for _, tc := range []struct {
		name       string
		capture    *ibkrlib.SettledCashScheduleCapture
		observed   bool
		wantStatus string
		wantLow    float64
		wantReason string
	}{
		{"pending outflow: the final balance is the low", settledScheduleCapture("initial_complete", settledScheduleFixture("USD", 97000, 60000)), true, rpc.SettledCashScheduleAdmitted, 60000, ""},
		{"pending inflow: today's balance is the low", settledScheduleCapture("initial_complete", settledScheduleFixture("USD", 26000, 60000.4)), true, rpc.SettledCashScheduleAdmitted, 26000, ""},
		{"the securities segment lowers the bound", settledScheduleCapture("initial_complete", segment), true, rpc.SettledCashScheduleAdmitted, 4000, ""},
		{"a fill TWS has not re-sent", settledScheduleCapture("initial_complete", settledScheduleFixture("USD", 97000, 58000)), true, rpc.SettledCashScheduleHeld, 0, "does not end at current trade-date cash"},
		{"stream not downloaded", settledScheduleCapture("initial_pending", settledScheduleFixture("USD", 60000)), true, rpc.SettledCashScheduleHeld, 0, "stream is initial pending"},
		{"receipt truncated", &ibkrlib.SettledCashScheduleCapture{StreamStatus: "initial_complete", Truncated: true, Schedules: map[string]ibkrlib.SettledCashSchedule{"USD": settledScheduleFixture("USD", 60000)}}, true, rpc.SettledCashScheduleHeld, 0, "more settlement schedules"},
		{"invalid value", settledScheduleCapture("initial_complete", invalid), true, rpc.SettledCashScheduleHeld, 0, "strictly ascend"},
		{"no trade-date cash to reconcile with", settledScheduleCapture("initial_complete", settledScheduleFixture("USD", 60000)), false, rpc.SettledCashScheduleHeld, 0, "no current USD trade-date cash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &rpc.AccountResult{BaseCurrency: "EUR", CurrencyExposure: []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 60000, CashObserved: tc.observed}, {Currency: "GBP", CashCcy: 5, CashObserved: true}},
				BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 8000, CashObserved: true}}
			AnnotateSettledSchedules(res, tc.capture)
			got := res.CurrencyExposure[0].SettledCashSchedule
			if got == nil || got.Status != tc.wantStatus || !strings.Contains(got.Reason, tc.wantReason) || len(got.Points) != len(tc.capture.Schedules["USD"].Points) {
				t.Fatalf("schedule = %+v, want %s %q", got, tc.wantStatus, tc.wantReason)
			}
			if tc.wantStatus == rpc.SettledCashScheduleAdmitted && (got.Low == nil || *got.Low != tc.wantLow) || tc.wantStatus == rpc.SettledCashScheduleHeld && got.Low != nil {
				t.Fatalf("low = %v, want %v", got.Low, tc.wantLow)
			}
			if res.CurrencyExposure[1].SettledCashSchedule != nil || res.BaseCurrencyLedger.SettledCashSchedule != nil || res.CurrencyExposure[0].SettledCashCcy != nil {
				t.Fatal("a currency without a schedule gained one, or the ledger field was rewritten")
			}
		})
	}
	res := &rpc.AccountResult{CurrencyExposure: []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 1, CashObserved: true}}}
	AnnotateSettledSchedules(res, nil)
	if res.CurrencyExposure[0].SettledCashSchedule != nil {
		t.Fatal("no capture invented a schedule")
	}
}

func TestSettledCashScheduleReachesTheSweep(t *testing.T) {
	res := &rpc.AccountResult{AccountID: "DU1234567", BaseCurrency: "EUR",
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 60000, CashObserved: true, ExchangeRate: 0.9}},
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 8000, CashObserved: true, ExchangeRate: 1},
		Authority: &rpc.AccountDataAuthority{Scope: rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}, Availability: rpc.AccountDataAvailable,
			Freshness: rpc.AccountDataFreshnessCurrent, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}}}
	AnnotateSettledSchedules(res, settledScheduleCapture("initial_complete", settledScheduleFixture("USD", 97000, 60000), settledScheduleFixture("EUR", 3500, 8000)))
	_, ledger, reason := LedgerAt(res, time.Now().UTC())
	if reason != "" || ledger["USD"].Settled == nil || *ledger["USD"].Settled != 60000 || ledger["USD"].SettledSourceKind != "native_tws_settlement_schedule" ||
		ledger["EUR"].Settled == nil || *ledger["EUR"].Settled != 3500 {
		t.Fatalf("sweep ledger = %+v %q", ledger, reason)
	}
	res.CurrencyExposure[0].SettledCashCcy = new(59000.0)
	if row := observeCash(res.CurrencyExposure[0], res, time.Now()); *row.Settled != 59000 || row.SettledSourceKind != "minimum_of_native_tws_ledger_and_schedule" {
		t.Fatalf("ledger and schedule = %+v", row)
	}

	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"USD": 60000, "EUR": 8000})
	in.Settlement = Settlement{Reason: "the order journal cannot certify settlement"}
	in.Ledger["USD"], in.Ledger["EUR"] = ledger["USD"], ledger["EUR"]
	plan := PlanFor(policy, in, now)
	usd, eur := currencyOf(t, plan, "USD").Status, currencyOf(t, plan, "EUR").Status
	if usd.State == rpc.CashSweepStateSettlementUnknown || usd.SettledCashSource != rpc.CashSweepSettledSourceBroker || usd.SettledSourceKind != "native_tws_settlement_schedule" ||
		*usd.SettledCash != 60000 || *usd.Cash != 60000 {
		t.Fatalf("USD with an admitted schedule = %+v", usd)
	}
	if eur.State == rpc.CashSweepStateSettlementUnknown || *eur.SettledCash != 3500 || *eur.Cash != 3500 {
		t.Fatalf("EUR spends only today's settled balance before Monday's inflow = %+v", eur)
	}

	// A held schedule keeps settlement unknown and says why.
	held := *res.CurrencyExposure[0].SettledCashSchedule
	held.Status, held.Low, held.Reason = rpc.SettledCashScheduleHeld, nil, "TWS's USD settlement schedule does not end at current trade-date cash; waiting for TWS's next account update"
	row := res.CurrencyExposure[0]
	row.SettledCashCcy, row.SettledCashSchedule = nil, &held
	in.Ledger["USD"] = observeCash(row, res, time.Now())
	if st := currencyOf(t, PlanFor(policy, in, now), "USD").Status; st.State != rpc.CashSweepStateSettlementUnknown || st.Reason != held.Reason || st.Cash != nil {
		t.Fatalf("held schedule = %+v", st)
	}
}

// Settled cash comes from the broker's ledger field when it is there; the
// journal is the fallback; settlement_unknown only when both are missing.
func TestCashSweepSettledCashFromBroker(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	withBroker := func(settled float64) Input {
		in := testInput(map[string]float64{"USD": 60000})
		row := in.Ledger["USD"]
		row.Settled = new(settled)
		in.Ledger["USD"] = row
		return in
	}
	// Journal gap, broker tag present: the broker's figure decides and every
	// unsettled net proceed counts toward keep_cash on the redeem side.
	in := withBroker(52000)
	in.Settlement = Settlement{Reason: "the daemon started inside the window"}
	st := currencyOf(t, PlanFor(policy, in, now), "USD").Status
	if st.State != rpc.CashSweepStateInvest || st.SettledCashSource != rpc.CashSweepSettledSourceBroker || *st.SettledCash != 52000 || *st.Cash != 52000 ||
		*st.PendingRedemptions != 8000 || *st.Free != 47000 {
		t.Fatalf("broker settled, journal gap = %+v", st)
	}
	// Journal known too: pending redemptions are the journal's equivalent sales.
	in = withBroker(52000)
	in.Settlement.EquivalentSales["USD"] = 300
	in.Settlement.SaleProceeds["USD"] = 9999 // ignored: the broker's settled cash wins
	st = currencyOf(t, PlanFor(policy, in, now), "USD").Status
	if st.SettledCashSource != rpc.CashSweepSettledSourceBroker || *st.SettledCash != 52000 || *st.PendingRedemptions != 300 {
		t.Fatalf("broker settled, journal known = %+v", st)
	}
	// No broker tag: the journal derivation, labelled as such.
	in = testInput(map[string]float64{"USD": 60000})
	in.Settlement.SaleProceeds["USD"] = 8000
	st = currencyOf(t, PlanFor(policy, in, now), "USD").Status
	if st.SettledCashSource != rpc.CashSweepSettledSourceJournal || *st.SettledCash != 52000 {
		t.Fatalf("journal settled = %+v", st)
	}
	// Neither: settlement_unknown, naming the missing ledger field.
	in.Settlement = Settlement{Reason: "no order journal is attached"}
	st = currencyOf(t, PlanFor(policy, in, now), "USD").Status
	if st.State != rpc.CashSweepStateSettlementUnknown || !strings.Contains(st.Reason, "SettledCash") || st.SettledCashSource != "" || st.Cash != nil {
		t.Fatalf("both unknown = %+v", st)
	}
	// A non-finite broker figure is not an observation.
	in = withBroker(0)
	*in.Ledger["USD"].Settled = math.NaN()
	in.Settlement = Settlement{Reason: "gap"}
	if st := currencyOf(t, PlanFor(policy, in, now), "USD").Status; st.State != rpc.CashSweepStateSettlementUnknown {
		t.Fatalf("NaN settled = %+v", st)
	}
}

// The ledger's SettledCash reaches the account result per currency and the
// sweep's ledger; an absent field stays nil.
func TestLedgerSettledCashReachesTheSweep(t *testing.T) {
	res := &rpc.AccountResult{BaseCurrency: "EUR", CurrencyExposure: []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 6000}, {Currency: "GBP", CashCcy: 5}}}
	AnnotateLedgerCash(res, map[string]broker.CurrencyLedger{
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
	_, ledger, reason := LedgerAt(res, time.Now().UTC())
	if reason != "" || ledger["USD"].Settled == nil || *ledger["USD"].Settled != 5500 || ledger["GBP"].Settled != nil || *ledger["EUR"].Settled != 7000 {
		t.Fatalf("sweep ledger = %+v %q", ledger, reason)
	}
}

// The ledger is read only from a current, one-shot account summary; the base
// currency comes from its own row.
func TestCashSweepLedgerFromAccount(t *testing.T) {
	acct := &rpc.AccountResult{AccountID: "DU1234567", BaseCurrency: "EUR",
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 12000, CashObserved: true, ExchangeRate: 0.9}, {Currency: "GBP", CashCcy: 0, ExchangeRate: 1.1}},
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 8000, CashObserved: true, ExchangeRate: 1},
		Authority: &rpc.AccountDataAuthority{Scope: rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: "paper"}, Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent,
			Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}},
	}
	base, ledger, reason := LedgerAt(acct, time.Now().UTC())
	if reason != "" || base != "EUR" || ledger["USD"] != (LedgerRow{Observed: true, TradeDate: 12000, ExchangeRate: 0.9}) ||
		ledger["EUR"] != (LedgerRow{Observed: true, TradeDate: 8000, ExchangeRate: 1}) || ledger["GBP"].Observed {
		t.Fatalf("ledger = %s %+v %q", base, ledger, reason)
	}
	acct.Authority.Fields.CurrencyExposure = false
	if _, _, reason := LedgerAt(acct, time.Now().UTC()); reason == "" {
		t.Fatal("a cached ledger was read as current")
	}
	acct.Authority.Freshness = rpc.AccountDataFreshnessUnknown
	if _, _, reason := LedgerAt(acct, time.Now().UTC()); reason == "" {
		t.Fatal("a stale account was read")
	}
	// The presence flag reads every ledger dialect and never a missing key.
	raw := map[string]string{"$LEDGER:CashBalance_USD": "12000", "$LEDGER-CashBalance_GBP": "0", "CashBalance_CAD": "5", "CashBalance_CHF": "n/a", "TotalCashValue": "1"}
	for ccy, want := range map[string]bool{"USD": true, "GBP": true, "CAD": true, "CHF": false, "EUR": false} {
		if got := ledgerCashObserved(raw, ccy); got != want {
			t.Fatalf("%s observed = %v", ccy, got)
		}
	}
	res := &rpc.AccountResult{BaseCurrency: "EUR", CurrencyExposure: []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 12000}}}
	AnnotateLedgerCash(res, map[string]broker.CurrencyLedger{"USD": {CashBalance: 12000, ExchangeRate: 0.9}, "EUR": {CashBalance: 8000, NetLiquidationByCurrency: 9000, ExchangeRate: 1}},
		map[string]string{"$LEDGER:CashBalance_USD": "12000", "$LEDGER:CashBalance_EUR": "8000"})
	if !res.CurrencyExposure[0].CashObserved || res.BaseCurrencyLedger == nil || res.BaseCurrencyLedger.CashCcy != 8000 || !res.BaseCurrencyLedger.CashObserved || res.BaseCurrencyLedger.ExchangeRate != 1 {
		t.Fatalf("annotated = %+v / %+v", res.CurrencyExposure, res.BaseCurrencyLedger)
	}
}
