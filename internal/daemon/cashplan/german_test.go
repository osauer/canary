// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCashSweepGermanBindingRejectsAmbiguityAndContradictions(t *testing.T) {
	now := testNow()
	for name, change := range map[string]func(*fakeGermanBillSource, *[]ibkrlib.BondContractDetails){
		"unreachable": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.issuerErr = errors.New("unavailable")
		},
		"foreign issuer": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) { s.issuer.ISIN = synthDEBill2 },
		"stale": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.issuer.FetchedAt = now.Add(-bondsource.ReceiptMaxAge - time.Second)
		},
		"future": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.issuer.FetchedAt = now.Add(time.Second)
		},
		"not issued": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.issuer.IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 1)
		},
		"matured": func(s *fakeGermanBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.issuer.MaturityDate = marketcal.UTCDay(now)
		},
		"maturity contradiction": func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Maturity = "20260230" },
		"ISIN contradiction": func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) {
			(*l)[0].SecIDs = map[string]string{"ISIN": synthDEBill2}
		},
		"IBCID contradiction":    func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].CUSIPField = "IBCID8452" },
		"currency contradiction": func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Currency = "USD" },
		"not BILL":               func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].SecType = "BOND" },
		"coupon":                 func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Coupon = 1 },
		"partial frame":          func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Complete = false },
		"ambiguous query": func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) {
			b := (*l)[0]
			b.ConID++
			*l = append(*l, b)
		},
		"sibling date": func(_ *fakeGermanBillSource, l *[]ibkrlib.BondContractDetails) {
			b := (*l)[0]
			b.Maturity = "20261105"
			*l = append(*l, b)
		},
	} {
		t.Run(name, func(t *testing.T) {
			src, line := syntheticGermanBoundSource(now)
			lines := []ibkrlib.BondContractDetails{line}
			change(src, &lines)
			if _, err := GermanCandidate(context.Background(), src, lines, lines[0], synthDEBill, now); err == nil {
				t.Fatal("contradictory issuer/broker evidence admitted")
			}
		})
	}
}
