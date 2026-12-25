// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCashSweepHeldMaturityRefusesUnboundEvidence(t *testing.T) {
	now := testNow()
	for name, change := range map[string]func(*fakeBillSource, *[]ibkrlib.BondContractDetails){
		"no public match": func(s *fakeBillSource, _ *[]ibkrlib.BondContractDetails) { s.bills = nil },
		"stale": func(s *fakeBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.at = now.Add(-bondsource.ReceiptMaxAge - time.Second)
		},
		"future": func(s *fakeBillSource, _ *[]ibkrlib.BondContractDetails) { s.at = now.Add(time.Second) },
		"not issued": func(s *fakeBillSource, _ *[]ibkrlib.BondContractDetails) {
			s.bills[1].IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 1).Format(time.DateOnly)
		},
		"conflicting public date": func(s *fakeBillSource, _ *[]ibkrlib.BondContractDetails) {
			b := s.bills[1]
			b.MaturityDate = marketcal.UTCDay(now).AddDate(0, 0, 36).Format(time.DateOnly)
			s.bills = append(s.bills, b)
		},
		"malformed broker": func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Maturity = "2026-02-30" },
		"coupon":           func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Coupon = 1 },
		"wrong sec type":   func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].SecType = "BOND" },
		"wrong currency":   func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].Currency = "EUR" },
		"sibling maturity": func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) {
			b := (*l)[0]
			b.Maturity = "20261106"
			*l = append(*l, b)
		},
		"sibling currency": func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) {
			b := (*l)[0]
			b.Currency = "EUR"
			*l = append(*l, b)
		},
		"identifier channel": func(_ *fakeBillSource, l *[]ibkrlib.BondContractDetails) { (*l)[0].SecIDs["CUSIP"] = synthCUSIP60 },
	} {
		t.Run(name, func(t *testing.T) {
			src := usBillSource(now)
			line := bondline.LineForTest(8401, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 35))
			line.Maturity = ""
			lines := []ibkrlib.BondContractDetails{line}
			change(src, &lines)
			if date, _, _, err := HeldMaturity(src, lines, lines[0], now); err == nil {
				t.Fatalf("unbound date admitted: %s", date)
			}
		})
	}
}

func TestCashSweepNativeHeldMaturityRejectsIdentifierPrecedence(t *testing.T) {
	now := testNow()
	line := bondline.LineForTest(8401, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 35))
	line.SecIDs[ibkrlib.BondIdentifierCUSIP] = synthCUSIP60
	if _, _, _, err := HeldMaturity(nil, []ibkrlib.BondContractDetails{line}, line, now); err == nil {
		t.Fatal("native maturity hid conflicting issuer identity")
	}
}
