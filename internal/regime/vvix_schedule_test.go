// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

func TestVVIXScheduleSourceGradeKeepsRealAge(t *testing.T) {
	now := time.Date(2026, 9, 8, 7, 0, 0, 0, time.UTC)
	deadline := time.Date(2026, 9, 8, 20, 15, 0, 0, time.UTC)
	value := 84.0
	r := rpc.RegimeSnapshotResult{
		AsOf: now,
		VIXTermStructure: rpc.RegimeVIXTerm{Status: rpc.RegimeStatusStale, RegimeIndicatorMeta: rpc.RegimeIndicatorMeta{
			Band: "green", AsOf: &rpc.RegimeAsOfSummary{Time: now}, Freshness: &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue},
		}},
		VolOfVol: rpc.RegimeVolOfVol{Status: rpc.RegimeStatusOK, Last: &value, RegimeIndicatorMeta: rpc.RegimeIndicatorMeta{
			Band: "green", AsOf: &rpc.RegimeAsOfSummary{Time: now.Add(-103 * time.Hour)},
			Freshness: &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue, NextDueAt: &deadline},
		}},
	}
	r.SourceHealth = BuildSourceHealth(&r, now)
	if grade := regimeSourceHealthGrade(r, "vol"); grade != rpc.RegimeCurrencyGradeNone {
		t.Fatalf("calendar-vouched source grade=%s", grade)
	}
	if r.SourceHealth[0].AgeSeconds <= r.SourceHealth[0].MaxAgeSeconds {
		t.Fatal("calendar context must retain the real observation age")
	}
	r.AsOf = deadline
	if grade := regimeSourceHealthGrade(r, "vol"); grade != rpc.RegimeCurrencyGradeFatal {
		t.Fatalf("expired schedule grade=%s", grade)
	}
}
