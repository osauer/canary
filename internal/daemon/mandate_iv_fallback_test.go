// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
)

// The fallback binds only once every key of [mandate.iv_fallback] is
// written; a half-written table keeps it off.
func TestMandatePolicyNumbersTakeOnlyAWholeFallbackTable(t *testing.T) {
	c := testMandateConstitution()
	if riskcapital.MandatePolicyNumbers(c).IVFallback != nil {
		t.Fatal("no table, no fallback")
	}
	c.Mandate.IVFallback = &risk.ConstitutionMandateIVFallback{ShortBandPct: new(65.0), MonthBandPct: new(15.0), LongBandPct: new(8.0), MeasuredPct: new(5.0)}
	if riskcapital.MandatePolicyNumbers(c).IVFallback != nil {
		t.Fatal("a half-written table must keep the fallback off")
	}
	c.Mandate.IVFallback.RangePct = new(20.0)
	got := riskcapital.MandatePolicyNumbers(c).IVFallback
	if got == nil || *got != (mandate.IVFallback{ShortBandPct: 65, MonthBandPct: 15, LongBandPct: 8, MeasuredPct: 5, RangePct: 20}) {
		t.Fatalf("fallback = %+v", got)
	}
}
