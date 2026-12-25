// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cboePendingSnapshot is a regime snapshot whose Cboe files both end at a
// synthetic Tuesday close, as when Cboe stops publishing for a few days: the
// VIX3M cross-check is unverified and VVIX ages toward its budget.
func cboePendingSnapshot(asOf time.Time, officialDate string) *rpc.RegimeSnapshotResult {
	vix, vix3m, vvix := 16.0, 18.0, 83.0
	r := &rpc.RegimeSnapshotResult{AsOf: asOf}
	r.VIXTermStructure = rpc.RegimeVIXTerm{
		Status: rpc.RegimeStatusOK, VIX: &vix, VIX3M: &vix3m,
		VIXQuality:        &rpc.Quality{AsOf: asOf.Add(-time.Hour), FreshnessClass: rpc.FreshnessFrozen},
		VIX3MQuality:      &rpc.Quality{AsOf: asOf.Add(-time.Hour), FreshnessClass: rpc.FreshnessFrozen},
		VIX3MCrossCheck:   rpc.VIX3MCrossCheckUnverified,
		VIX3MOfficial:     &vix3m,
		VIX3MOfficialDate: officialDate,
	}
	r.VolOfVol = rpc.RegimeVolOfVol{Status: rpc.RegimeStatusOK, AsOfDate: officialDate, Last: &vvix}
	r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable"
	r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", "unavailable"
	return r
}

func regimeHealthRows(t *testing.T, r *rpc.RegimeSnapshotResult, now time.Time, lastSuccess time.Time) map[string]rpc.DataSourceHealth {
	t.Helper()
	regimecore.AnnotateMetadata(r, regimecore.ApplyStreaks(r, nil))
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	raw, _ := json.Marshal(r)
	s := &Server{regime: regimeRuntime{regimeSnapshots: regimecore.NewSnapshotCacheForTest(regimecore.SnapshotCacheTestConfig{Raw: raw, Fingerprint: r.Fingerprint, Revision: 1, LastSuccessAt: lastSuccess, FreshFor: time.Hour, Now: func() time.Time { return now }})}}
	if _, err := s.regime.regimeSnapshots.Current(); err != nil {
		t.Fatalf("invalid fixture: %v", err)
	}
	rows := map[string]rpc.DataSourceHealth{}
	for _, row := range datahealth.RegimeRows(s.regime.regimeSnapshots, s.regime.regimeSeries, now) {
		rows[row.ID] = row
	}
	return rows
}

// TestRegimeHealthNamesCboePublicationGap witnesses the vix_term and vvix
// rows that read "limited" with no cause while Cboe's files were reachable
// but had stopped at an older close. Each now names the upstream publication
// gap, the newest official close and since when the gap limits it; a failed
// read, a row limited for another reason, or an outdated publication does not.
func TestRegimeHealthNamesCboePublicationGap(t *testing.T) {
	friday := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)   // 06:00 New York, before the window
	saturday := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC) // Wednesday's and Thursday's closes are due
	for _, tc := range []struct {
		name, id, want string
		now            time.Time
		since          time.Time
	}{
		{"vix_term", "regime:vix_term", "Cboe publication pending · last official close 2026-09-22 · unverified since 2026-09-24 20:30Z", friday, time.Date(2026, 9, 24, 20, 30, 0, 0, time.UTC)},
		// A close is due at 09:30 New York the morning after the next session
		// (volOfVolDue): Wednesday's close, the first after 2026-09-22, was
		// due on Thursday at 09:30 (13:30Z).
		{"vvix", "regime:vvix", "Cboe publication pending · last official close 2026-09-22 · overdue since 2026-09-24 13:30Z", saturday, time.Date(2026, 9, 24, 13, 30, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := regimeHealthRows(t, cboePendingSnapshot(tc.now, "2026-09-22"), tc.now, tc.now)[tc.id]
			if row.State != "limited" || row.CadenceState != "overdue" {
				t.Fatalf("fixture is not a limited overdue row: %+v", row)
			}
			if row.Cause != rpc.DataHealthCauseUpstreamPublicationPending || row.OfficialDate != "2026-09-22" || !row.PendingSince.Equal(tc.since) || row.Receiving != tc.want {
				t.Fatalf("publication gap not named: cause=%q official=%q since=%s receiving=%q", row.Cause, row.OfficialDate, row.PendingSince, row.Receiving)
			}
			if strings.Contains(row.Action, "reachable") {
				t.Fatalf("action blames reachability: %q", row.Action)
			}
		})
	}
	// A file that stopped months ago is not a late publication. Past the
	// volatility inputs' age bound the row keeps its facts and counts as a
	// concern, so status does not read READY on it.
	later := saturday.AddDate(0, 0, 60)
	for _, id := range []string{"regime:vix_term", "regime:vvix"} {
		row := regimeHealthRows(t, cboePendingSnapshot(later, "2026-09-22"), later, later)[id]
		if row.State != "limited" || row.Cause != "" || row.OfficialDate != "2026-09-22" || len(row.ProblemIDs) != 1 {
			t.Fatalf("%s: a file two months behind still reads as an expected delay: %+v", id, row)
		}
	}

	// Friday 06:00 New York holding Wednesday's close: Thursday's close is not
	// due until 09:30, so there is no gap to name.
	onSchedule := cboePendingSnapshot(friday, "2026-09-22")
	onSchedule.VolOfVol.AsOfDate = "2026-09-23"
	if row := regimeHealthRows(t, onSchedule, friday, friday)["regime:vvix"]; row.Cause != "" || row.State == "limited" {
		t.Fatalf("VVIX on its schedule named a gap: %+v", row)
	}

	failedRead := cboePendingSnapshot(friday, "2026-09-22")
	failedRead.VIXTermStructure.VIX3MOfficialDate, failedRead.VIXTermStructure.VIX3MOfficial = "", nil
	otherCause := cboePendingSnapshot(friday, "2026-09-22")
	otherCause.VIXTermStructure.VIXQuality = nil
	for name, tc := range map[string]struct {
		r           *rpc.RegimeSnapshotResult
		lastSuccess time.Time
	}{
		"failed read":          {failedRead, friday},
		"also limited":         {otherCause, friday},
		"outdated publication": {cboePendingSnapshot(friday, "2026-09-22"), friday.Add(-2 * time.Hour)},
	} {
		row := regimeHealthRows(t, tc.r, friday, tc.lastSuccess)["regime:vix_term"]
		if row.State != "limited" || row.Cause != "" || row.OfficialDate != "" || !row.PendingSince.IsZero() {
			t.Fatalf("%s: named a publication gap it cannot establish: %+v", name, row)
		}
	}
}

// TestRegimeWarningsNameCboePublicationGap witnesses the VIX3M warning that
// told the operator to retry once Cboe's file was reachable although it had
// been read and was merely unpublished, and VVIX, which said nothing when its
// close aged past the budget until the row turned stale three days later.
func TestRegimeWarningsNameCboePublicationGap(t *testing.T) {
	codes := func(r *rpc.RegimeSnapshotResult) map[string]rpc.RegimeWarning {
		out := map[string]rpc.RegimeWarning{}
		for _, w := range regimecore.BuildWarnings(r) {
			out[w.Code] = w
		}
		return out
	}
	friday := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	onSchedule := cboePendingSnapshot(friday, "2026-09-22")
	onSchedule.VolOfVol.AsOfDate = "2026-09-23"
	got := codes(onSchedule)
	pending, ok := got["vix3m_official_close_pending"]
	if !ok || strings.Contains(pending.Action, "reachable") || !strings.Contains(pending.Message, "2026-09-22") || !strings.Contains(pending.Message, "2026-09-24 20:30Z") {
		t.Fatalf("VIX3M publication gap misreported: %+v", got)
	}
	if _, ok := got["vvix_official_close_pending"]; ok {
		t.Fatal("VVIX on its schedule warned")
	}
	failedRead := cboePendingSnapshot(friday, "2026-09-22")
	failedRead.VIXTermStructure.VIX3MOfficialDate = ""
	if w, ok := codes(failedRead)["vix3m_official_close_unavailable"]; !ok || !strings.Contains(w.Action, "reachable") {
		t.Fatalf("failed VIX3M read lost its reachability warning: %+v", w)
	}

	saturday := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	vvix, ok := codes(cboePendingSnapshot(saturday, "2026-09-22"))["vvix_official_close_pending"]
	if !ok || strings.Contains(vvix.Action, "reachable") || !strings.Contains(vvix.Message, "2026-09-24 13:30Z") || strings.Contains(vvix.Impact, "four-day budget") {
		t.Fatalf("overdue VVIX stayed silent or misreported: %+v", vvix)
	}
	stale := cboePendingSnapshot(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), "2026-09-22")
	stale.VolOfVol.Status = rpc.RegimeStatusStale
	warnings := regimecore.BuildWarnings(stale)
	if !slices.ContainsFunc(warnings, func(w rpc.RegimeWarning) bool { return w.Code == "vvix_official_close_pending" }) ||
		slices.ContainsFunc(warnings, func(w rpc.RegimeWarning) bool {
			return w.Scope == "vol_of_vol" && strings.Contains(w.Action, "reachable")
		}) {
		t.Fatalf("week-old VVIX blamed reachability or lost its cause: %+v", warnings)
	}
}
