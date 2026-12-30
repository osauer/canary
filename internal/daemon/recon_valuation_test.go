// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReconLegacySampleNeedsValuationBasis(t *testing.T) {
	s := newReconV3TestServer(t)
	now := time.Now().UTC()
	scope := stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}
	s.policies.riskCapital.Observe(98000, now, s.policies.riskPolicies.snapshot().policy, scope, true)
	day := utcDate(now.Year(), now.Month(), now.Day())
	got := s.reconEquityCheck(reconcile.Merged{EquityByDay: map[string]flexstmt.EquityRow{"day": {ReportDate: day, TotalBase: 100000}}}, scope)
	if got.DivergencePct != nil {
		t.Fatalf("date-only sample produced a policy divergence: %v; valuation and FX basis are unproved", *got.DivergencePct)
	}
	if got.RuntimeEquityBase == nil || *got.RuntimeEquityBase != 98000 {
		t.Fatal("the original runtime observation must remain available as evidence")
	}
}

func reconValuationFixture() (flexstmt.EquityRow, flexstmt.Statement, rpc.ReconRuntimeValuation) {
	day := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	row := flexstmt.EquityRow{ReportDate: day, TotalBase: 100000}
	st := flexstmt.Statement{AccountID: "U1234567", FromDate: day, ToDate: day, WhenGenerated: day.Add(30 * time.Hour), Equity: []flexstmt.EquityRow{row},
		FX:        &flexstmt.FXSnapshot{Day: "2026-09-23", SingleDay: true, BaseCurrency: "EUR", NAV: 100000, Book: map[string]float64{"EUR": 50000, "USD": 50000}, Rates: map[string]float64{"EUR": 1, "USD": 1}},
		Positions: []flexstmt.OpenPosition{{ConID: 101, AccountID: "U1234567", Currency: "USD", AssetClass: "STK", ReportDate: day, LevelOfDetail: "SUMMARY", Quantity: new(100.0), Multiplier: new(1.0), MarkPrice: new(100.0)}},
	}
	sample := rpc.ReconRuntimeValuation{AsOf: day.Add(22 * time.Hour), BaseCurrency: "EUR", EquityBase: 98000,
		Currencies: map[string]rpc.ReconNativeValuation{"EUR": {Equity: 50000, FXRate: 1}, "USD": {Equity: 50000, FXRate: .96}},
		Positions:  []rpc.ReconPositionValuation{{ConID: 101, Currency: "USD", AssetClass: "STK", Quantity: 100, Multiplier: 1, MarketValue: 10000, Mark: 100, ObservedAt: day.Add(22 * time.Hour)}},
	}
	return row, st, sample
}

func TestReconCommonValuationBasis(t *testing.T) {
	for _, tc := range []struct {
		name                string
		price, fx, residual float64
	}{
		{"FX alone", 100, .96, 0}, {"marks alone", 90, .9, 0}, {"FX and marks", 90, .96, 0}, {"real residual retained", 90, .96, -2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, st, sample := reconValuationFixture()
			row.TotalBase, st.FX.NAV = 95000, 95000
			st.Equity[0] = row
			st.FX.Rates["USD"] = .9
			sample.Positions[0].Mark, sample.Positions[0].MarketValue = tc.price, 100*tc.price
			native := 40000 + 100*tc.price
			sample.Currencies["USD"] = rpc.ReconNativeValuation{Equity: native, FXRate: tc.fx}
			sample.EquityBase = 50000 + native*tc.fx + tc.residual
			got := reconcile.CompareValuation(row, st, sample)
			if got.Comparability != "comparable" || got.DivergencePct == nil || math.Abs(*got.DivergencePct-tc.residual/row.TotalBase*100) > 1e-10 {
				t.Fatalf("comparison=%+v", got)
			}
			if got.Evidence == nil || got.Evidence.UnallocatedRuntimeBase != tc.residual || got.RuntimeAsOf != sample.AsOf || *got.RuntimeEquityBase != sample.EquityBase {
				t.Fatalf("lost original evidence: %+v", got)
			}
			pol := newReconV3TestServer(t).policies.riskPolicies.snapshot().policy
			originalLimit := *pol.Recon.MaxEquityDivergencePct
			rep := cleanReconReport(sample.AsOf)
			rep.Equity = got
			if autoExtendEligible(rpc.RiskPolicyStatusActive, pol, rep, sample.AsOf) != (tc.residual == 0) {
				t.Fatal("normalization hid a real breach or rejected a valuation-only difference")
			}
			if *pol.Recon.MaxEquityDivergencePct != originalLimit {
				t.Fatal("changed policy limit")
			}
		})
	}
}

func TestReconValuationEvidenceSurvivesRestartAndIsScoped(t *testing.T) {
	store, pol, now := recoveryStore(t)
	row, statement, sample := reconValuationFixture()
	*now = sample.AsOf
	store.ObserveWithValuation(sample.EquityBase, riskcapital.MandatePnLReading{}, sample.AsOf, pol, testLiveObserveScope, true, &sample)
	check := reconcile.CompareValuation(row, statement, sample)
	rep := &rpc.ReconResult{ReportID: "recon-test-evidence", Equity: check}
	if err := store.RetainReconValuation(rep, testLiveObserveScope); err != nil {
		t.Fatal(err)
	}
	// The caller's maps must not mutate retained evidence.
	sample.Currencies["USD"] = rpc.ReconNativeValuation{Equity: 1, FXRate: 1}
	restarted := riskcapital.NewStore(func() time.Time { return *now }, nil)
	if err := restarted.BindCore(t.Context(), store.CoreStoreForTest()); err != nil {
		t.Fatal(err)
	}
	ctx, err := restarted.ReplayContextForScope(testLiveObserveScope)
	if err != nil {
		t.Fatal(err)
	}
	retained, ok := ctx.DailyValuation["2026-09-23"]
	if !ok || retained.Currencies["USD"].Equity != 50000 || retained.AsOf != *now {
		t.Fatalf("retained=%+v", retained)
	}
	other := testLiveObserveScope
	other.Account = "U7654321"
	ctx, err = restarted.ReplayContextForScope(other)
	if err != nil {
		t.Fatal(err)
	}
	if len(ctx.DailyValuation) != 0 {
		t.Fatal("valuation leaked across account scopes")
	}
	payloads, err := restarted.GovernanceEventPayloadsForScope(t.Context(), testLiveObserveScope)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range payloads {
		var event struct {
			Kind   string                `json:"kind"`
			Equity *rpc.ReconEquityCheck `json:"equity"`
		}
		if json.Unmarshal(p, &event) == nil && event.Kind == "recon_valuation_evaluated" {
			found = event.Equity != nil && event.Equity.Evidence != nil && event.Equity.Evidence.Runtime.Currencies["USD"].Equity == 50000
		}
	}
	if !found {
		t.Fatal("reproducible comparison absent from durable journal")
	}
}

// A read just before UTC midnight can catch a portfolio frame stamped after
// it. That incomplete last sample must not displace the day's complete one,
// or the day's statement can never be compared (seen live).
func TestReconIncompleteLaterSampleKeepsDayComparable(t *testing.T) {
	store, pol, now := recoveryStore(t)
	row, statement, complete := reconValuationFixture()
	observe := func(sample rpc.ReconRuntimeValuation) {
		*now = sample.AsOf
		store.ObserveWithValuation(sample.EquityBase, riskcapital.MandatePnLReading{}, sample.AsOf, pol, testLiveObserveScope, true, &sample)
	}
	kept := func() rpc.ReconRuntimeValuation {
		ctx, err := store.ReplayContextForScope(testLiveObserveScope)
		if err != nil {
			t.Fatal(err)
		}
		return ctx.DailyValuation["2026-09-23"]
	}
	observe(complete)

	late := riskcapital.CloneReconValuation(complete)
	late.AsOf = complete.AsOf.Add(time.Hour + 59*time.Minute + 53*time.Second)
	late.Positions[0].ObservedAt = late.AsOf.Add(10 * time.Second)
	late.Reason = "runtime_position_basis_missing"
	observe(late)
	if got := kept(); got.Reason != "" || !got.AsOf.Equal(complete.AsOf) {
		t.Fatalf("incomplete late sample displaced the complete one: %+v", got)
	}
	if got := reconcile.CompareValuation(row, statement, kept()); got.Comparability != "comparable" {
		t.Fatalf("comparison=%+v", got)
	}

	// A later complete sample is better evidence and replaces the earlier one.
	later := riskcapital.CloneReconValuation(complete)
	later.AsOf = late.AsOf.Add(time.Second)
	later.Positions[0].ObservedAt = later.AsOf
	observe(later)
	if got := kept(); !got.AsOf.Equal(later.AsOf) {
		t.Fatalf("later complete sample was not kept: %+v", got)
	}
}

func TestReconReportIdentityPinsValuationEvidence(t *testing.T) {
	row, st, sample := reconValuationFixture()
	pol := newReconV3TestServer(t).policies.riskPolicies.snapshot().policy
	id := func(check *rpc.ReconEquityCheck) string {
		return reconcile.ReportID(nil, nil, nil, nil, nil, st.FromDate, st.ToDate, st.WhenGenerated, pol, "scope", check)
	}
	first := id(reconcile.CompareValuation(row, st, sample))
	sample.Currencies["USD"] = rpc.ReconNativeValuation{Equity: 50000, FXRate: .97}
	if id(reconcile.CompareValuation(row, st, sample)) == first {
		t.Fatal("changed FX evidence reused a report identity")
	}
}

func TestReconLatestStatementCannotBorrowOlderComparableEvidence(t *testing.T) {
	s := newReconV3TestServer(t)
	row, statement, sample := reconValuationFixture()
	now := sample.AsOf.Add(24 * time.Hour)
	s.policies.riskCapital.SetNow(func() time.Time { return now })
	scope := stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}
	s.policies.riskCapital.ObserveWithValuation(sample.EquityBase, riskcapital.MandatePnLReading{}, sample.AsOf, s.policies.riskPolicies.snapshot().policy, scope, true, &sample)
	latest := row
	latest.ReportDate = latest.ReportDate.Add(24 * time.Hour)
	merged := reconcile.Merge([]flexstmt.Statement{statement, {AccountID: statement.AccountID, WhenGenerated: statement.WhenGenerated.Add(24 * time.Hour), Equity: []flexstmt.EquityRow{latest}}})
	got := s.reconEquityCheck(merged, scope)
	if !got.StatementDate.Equal(latest.ReportDate) || got.DivergencePct != nil {
		t.Fatalf("borrowed older pair: %+v", got)
	}
}

// The broker delivers each day in three queries: year to date, the single
// day, and a 35-day window generated last. Only the single-day statement
// carries the day's closing FX basis; the windows read
// daily_statement_required. The newest generation still owns the equity
// row, but the closing basis comes from the newest statement that has one,
// so the window generated last cannot leave every report incomparable (from
// 39ee0097 it did, and the reconcile clock lapsed).
func TestReconClosingBasisComesFromTheSingleDayStatement(t *testing.T) {
	s := newReconV3TestServer(t)
	row, daily, sample := reconValuationFixture()
	s.policies.riskCapital.SetNow(func() time.Time { return sample.AsOf.Add(time.Hour) })
	scope := stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}
	s.policies.riskCapital.ObserveWithValuation(sample.EquityBase, riskcapital.MandatePnLReading{}, sample.AsOf, s.policies.riskPolicies.snapshot().policy, scope, true, &sample)
	window := func(days int, generated time.Duration) flexstmt.Statement {
		st := daily
		st.FromDate, st.WhenGenerated = row.ReportDate.AddDate(0, 0, -days), daily.WhenGenerated.Add(generated)
		st.FX = &flexstmt.FXSnapshot{Day: daily.FX.Day, Reason: "daily_statement_required"}
		return st
	}
	merged := reconcile.Merge([]flexstmt.Statement{window(265, -time.Minute), daily, window(34, 90*time.Minute)})
	got := s.reconEquityCheck(merged, scope)
	if got.Comparability != "comparable" || got.DivergencePct == nil {
		t.Fatalf("the window generated last hid the single day's closing basis: %+v", got)
	}
	// Without a single-day statement the day stays unproven.
	merged = reconcile.Merge([]flexstmt.Statement{window(265, -time.Minute), window(34, 90*time.Minute)})
	if got := s.reconEquityCheck(merged, scope); got.Comparability != "statement_basis_missing" || got.DivergencePct != nil {
		t.Fatalf("a window without a closing basis passed: %+v", got)
	}
}

// A daemon that ends calls Stop twice, from Start's own teardown and from its
// caller. The first call saves the last reading, and the second, with the store
// closed, must not say that it was lost.
func TestTheSecondStopReportsNoLostRiskCapital(t *testing.T) {
	store, pol, now := recoveryStore(t)
	_, _, sample := reconValuationFixture()
	*now = sample.AsOf
	store.ObserveWithValuation(sample.EquityBase, riskcapital.MandatePnLReading{}, sample.AsOf, pol, testLiveObserveScope, true, &sample)
	var log bytes.Buffer
	s := &Server{coreStore: store.CoreStoreForTest(), now: func() time.Time { return *now }, logger: NewLogger(&log, "warn")}
	s.policies.riskCapital = store
	s.Stop()
	s.Stop()
	if log.Len() > 0 {
		t.Fatalf("an orderly stop logged %s", log.String())
	}
}
