// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestVVIXHolidayContextPropagatesWithoutConfirming(t *testing.T) {
	now := time.Date(2026, 9, 8, 7, 0, 0, 0, time.UTC)
	ratio, vvix := 0.85, 125.0
	res := &rpc.RegimeSnapshotResult{
		AsOf: now,
		VIXTermStructure: rpc.RegimeVIXTerm{
			Status: rpc.RegimeStatusStale, Ratio: &ratio, VIX3MCrossCheck: rpc.VIX3MCrossCheckAgree,
			VIXQuality:   &rpc.Quality{AsOf: now, FreshnessClass: rpc.FreshnessFrozen},
			VIX3MQuality: &rpc.Quality{AsOf: now, FreshnessClass: rpc.FreshnessFrozen},
		},
		VolOfVol: rpc.RegimeVolOfVol{Status: rpc.RegimeStatusOK, AsOfDate: "2026-09-04", Last: &vvix},
	}
	streaks := newStoredStreaks(t)
	policies := regimecore.ApplyStreaks(res, streaks)
	regimecore.AnnotateMetadata(res, policies)
	if res.VolOfVol.Freshness.Class != rpc.RegimeFreshnessNotDue || res.VolOfVol.Streak != nil {
		t.Fatalf("holiday close banked a stress session: freshness=%+v streak=%+v", res.VolOfVol.Freshness, res.VolOfVol.Streak)
	}
	if res.VolOfVol.Eligibility != nil && res.VolOfVol.Eligibility.Eligible {
		t.Fatal("holiday context confirmed stress")
	}
	assertVol := func(want string) {
		t.Helper()
		for _, source := range regime.BuildSourceHealth(res, now) {
			if source.Source == "vol" {
				if source.Status != want || (want == rpc.SourceStatusOK && source.RefreshState != rpc.SourceRefreshNotDue) {
					t.Fatalf("vol source=%+v, want %s", source, want)
				}
				return
			}
		}
		t.Fatal("missing vol source")
	}
	assertVol(rpc.SourceStatusOK)
	if res.VolOfVol.Freshness.NextDueAt == nil {
		t.Fatal("scheduled context lacks a publication deadline")
	}
	for _, source := range regime.BuildSourceHealth(res, *res.VolOfVol.Freshness.NextDueAt) {
		if source.Source == "vol" && source.Status == rpc.SourceStatusOK {
			t.Fatal("retained snapshot stayed healthy at the next publication boundary")
		}
	}
	res.VIXTermStructure.Status = rpc.RegimeStatusOK
	for _, source := range regime.BuildSourceHealth(res, *res.VolOfVol.Freshness.NextDueAt) {
		if source.Source == "vol" && source.Status == rpc.SourceStatusOK {
			t.Fatal("retained OK rows hid the expired publication deadline")
		}
	}
	res.VIXTermStructure.Status = rpc.RegimeStatusStale
	deadline := res.VolOfVol.Freshness.NextDueAt
	res.VolOfVol.Freshness.NextDueAt = nil
	assertVol(rpc.SourceStatusStale)
	res.VolOfVol.Freshness.NextDueAt = deadline
	res.VIXTermStructure.AsOf.Time = now.Add(-5 * 24 * time.Hour)
	assertVol(rpc.SourceStatusStale)
	res.VIXTermStructure.AsOf.Time = now
	res.VIXTermStructure.Freshness.Class = rpc.RegimeFreshnessOverdue
	assertVol(rpc.SourceStatusStale)
}
