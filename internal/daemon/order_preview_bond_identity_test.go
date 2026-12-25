// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The preview takes who a bill is and when it matures from the cash plan's
// facts. What it then refuses, and in which words, is held here, so a change
// made for the plan's sake cannot let an order through: terms that name another
// bill, and a public receipt that is missing, from the future or older than 48
// hours.
func TestPreviewRefusesABillItsTermsDoNotName(t *testing.T) {
	now := cashSweepTestNow()
	const staleGerman = "German issuer evidence is not current, issued, and exact"
	const changedGerman = "the German bill's reviewed issuer maturity or instrument changed"
	german := rpc.OrderBondTerms{Instrument: policyfiles.SweepDEBubill, ISIN: synthDEBill, Maturity: marketcal.UTCDay(now).AddDate(0, 0, 100).Format(time.DateOnly),
		MaturitySource: rpc.CashSweepMaturitySourceGermanIssuer}
	for name, tc := range map[string]struct {
		change func(*fakeGermanBillSource, *rpc.OrderBondTerms)
		want   string
	}{
		"as reviewed":           {func(*fakeGermanBillSource, *rpc.OrderBondTerms) {}, ""},
		"receipt of 48 hours":   {func(s *fakeGermanBillSource, _ *rpc.OrderBondTerms) { s.issuer.FetchedAt = now.Add(-48 * time.Hour) }, ""},
		"older receipt":         {func(s *fakeGermanBillSource, _ *rpc.OrderBondTerms) { s.issuer.FetchedAt = now.Add(-48*time.Hour - 1) }, staleGerman},
		"receipt of the future": {func(s *fakeGermanBillSource, _ *rpc.OrderBondTerms) { s.issuer.FetchedAt = now.Add(1) }, staleGerman},
		"no receipt":            {func(s *fakeGermanBillSource, _ *rpc.OrderBondTerms) { s.issuer.FetchedAt = time.Time{} }, staleGerman},
		"stale before changed": {func(s *fakeGermanBillSource, o *rpc.OrderBondTerms) {
			s.issuer.FetchedAt, o.Maturity = time.Time{}, "2027-01-01"
		}, staleGerman},
		"other maturity":   {func(_ *fakeGermanBillSource, o *rpc.OrderBondTerms) { o.Maturity = "2027-01-01" }, changedGerman},
		"other instrument": {func(_ *fakeGermanBillSource, o *rpc.OrderBondTerms) { o.Instrument = policyfiles.SweepFRBTF }, changedGerman},
		"other source": {func(_ *fakeGermanBillSource, o *rpc.OrderBondTerms) {
			o.MaturitySource = rpc.CashSweepMaturitySourceBroker
		}, changedGerman},
		"another ISIN": {func(_ *fakeGermanBillSource, o *rpc.OrderBondTerms) { o.ISIN = synthDEBill2 }, staleGerman},
	} {
		t.Run("german "+name, func(t *testing.T) {
			src, line := syntheticGermanBoundSource(now)
			terms := german
			tc.change(src, &terms)
			sameRefusal(t, checkReviewedGermanBill(t.Context(), src, []ibkrlib.BondContractDetails{line}, line, terms, now), tc.want)
		})
	}

	const staleList = "the held bill needs a current dated TreasuryDirect list"
	us := rpc.OrderBondTerms{CUSIP: synthCUSIP35, Maturity: marketcal.UTCDay(now).AddDate(0, 0, 35).Format(time.DateOnly)}
	for name, tc := range map[string]struct {
		change func(*fakeBillSource, *rpc.OrderBondTerms)
		want   string
	}{
		"as reviewed":          {func(*fakeBillSource, *rpc.OrderBondTerms) {}, ""},
		"list of 48 hours":     {func(s *fakeBillSource, _ *rpc.OrderBondTerms) { s.at = now.Add(-48 * time.Hour) }, ""},
		"older list":           {func(s *fakeBillSource, _ *rpc.OrderBondTerms) { s.at = now.Add(-48*time.Hour - 1) }, staleList},
		"list of the future":   {func(s *fakeBillSource, _ *rpc.OrderBondTerms) { s.at = now.Add(1) }, staleList},
		"undated list":         {func(s *fakeBillSource, _ *rpc.OrderBondTerms) { s.at = time.Time{} }, staleList},
		"no reviewed maturity": {func(s *fakeBillSource, o *rpc.OrderBondTerms) { s.at, o.Maturity = time.Time{}, "" }, ""},
		"other CUSIP, no list": {func(s *fakeBillSource, o *rpc.OrderBondTerms) { s.at, o.CUSIP = time.Time{}, synthCUSIP60 }, "the bill's identifier changed after proposal review"},
		"other ISIN":           {func(_ *fakeBillSource, o *rpc.OrderBondTerms) { o.ISIN = synthDEBill }, "the bill's identifier changed after proposal review"},
		"other maturity":       {func(_ *fakeBillSource, o *rpc.OrderBondTerms) { o.Maturity = "2027-01-01" }, "the bill's maturity changed after proposal review"},
		"bill not on the list": {func(s *fakeBillSource, _ *rpc.OrderBondTerms) { s.bills = nil }, "the held CUSIP is absent from TreasuryDirect's issued bill list"},
	} {
		t.Run("treasury "+name, func(t *testing.T) {
			src := usBillSource(now)
			line := bondline.LineForTest(8401, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 35))
			line.Maturity = ""
			terms := us
			tc.change(src, &terms)
			sameRefusal(t, checkReviewedMaturity(src, []ibkrlib.BondContractDetails{line}, line, terms, now), tc.want)
		})
	}
}

func sameRefusal(t *testing.T, err error, want string) {
	t.Helper()
	got := ""
	if err != nil {
		got = err.Error()
	}
	if got != want {
		t.Fatalf("refusal = %q, want %q", got, want)
	}
}
