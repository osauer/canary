// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// gammaScheduleSnapshot is a complete regime snapshot published at at, every
// other row current, whose dealer gamma was computed at reading and is classed
// by the daemon's own schedule. A shut market serves the row ok or stale, by
// whether the reading's trading date has passed.
func gammaScheduleSnapshot(t *testing.T, status string, reading, at time.Time, refreshing bool) rpc.RegimeSnapshotResult {
	t.Helper()
	return regimeHoldSnapshot(t, at, func(r *rpc.RegimeSnapshotResult) {
		r.GammaZero.Status = status
		r.GammaZero.AsOf = &rpc.RegimeAsOfSummary{Time: reading}
		r.GammaZero.Envelope.Result.AsOf = reading
		r.GammaZero.Envelope.Refreshing = refreshing
		r.GammaZero.Freshness = regimecore.ApplyStreaks(r, nil)[rpc.RegimeIndicatorGammaZero].Freshness
	})
}

func gammaMonitorCurrent(t *testing.T, r *rpc.RegimeSnapshotResult) bool {
	t.Helper()
	for _, row := range rpc.CompactRegimeMonitor(r).Indicators {
		if row.Name == "Gamma" {
			return row.Current
		}
	}
	t.Fatal("the monitor has no gamma row")
	return false
}

// A dealer gamma reading stays valid until the next options session has had
// its chance to produce a newer one, however long the market is shut. Across
// the Christmas 2026 closure the reading passed three days on Sunday and
// regime alerts paused until Monday, though no newer reading could exist. A
// reading that missed a session is not covered, at any age.
func TestGammaReadingHoldsUntilTheNextOptionsSessionCanReplaceIt(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	const (
		christmasEve = "2026-12-24T18:52:00Z" // after the 13:00 New York early close
		friday       = "2026-12-18T20:50:00Z"
		beforeMLK    = "2027-01-15T20:50:00Z"
	)
	for _, tc := range []struct {
		name, reading, at string
		refreshing, want  bool
	}{
		{"Christmas, Sunday inside three days", christmasEve, "2026-12-27T18:00:00Z", false, true},
		{"Christmas, Sunday past three days", christmasEve, "2026-12-27T18:53:00Z", false, true},
		{"Christmas, Monday before the open", christmasEve, "2026-12-28T14:29:00Z", false, true},
		{"Christmas, Monday's first compute in flight", christmasEve, "2026-12-28T14:35:00Z", true, true},
		{"Monday holiday, Tuesday before the open", beforeMLK, "2027-01-19T14:00:00Z", false, true},

		{"Christmas, Monday open and nothing computing", christmasEve, "2026-12-28T14:35:00Z", false, false},
		{"Christmas, Monday's compute past its window", christmasEve, "2026-12-28T15:00:00Z", true, false},
		{"Christmas, Monday evening", christmasEve, "2026-12-28T23:00:00Z", false, false},
		{"ordinary Monday evening, Friday's reading", friday, "2026-12-21T23:00:00Z", false, false},
		{"Wednesday's session missed, a day-old reading", "2026-12-15T20:50:00Z", "2026-12-16T22:00:00Z", false, false},
		{"Thursday's session missed before the holiday", "2026-12-23T20:50:00Z", "2026-12-25T15:00:00Z", false, false},
	} {
		now := at(tc.at)
		for _, status := range []string{rpc.RegimeStatusOK, rpc.RegimeStatusStale} {
			r := gammaScheduleSnapshot(t, status, at(tc.reading), now, tc.refreshing)
			valid, covered, _, reason, _, _ := alertshadow.RegimeEvidence(r, now)
			if !valid || covered != tc.want {
				t.Errorf("%s, row %s: valid=%v covered=%v (%s), want covered=%v", tc.name, status, valid, covered, reason, tc.want)
			}
		}
	}

	sunday := gammaScheduleSnapshot(t, rpc.RegimeStatusOK, at(christmasEve), at("2026-12-27T19:00:00Z"), false)
	if !gammaMonitorCurrent(t, &sunday) {
		t.Error("the monitor does not rate the last session's gamma as current past three days")
	}
}

// A snapshot nobody replaced cannot carry its schedule past the session that
// ends it: the reading is judged at the moment it is observed. An ordinary
// weekend's reading then expires sooner than its three days.
func TestRetainedGammaScheduleEndsWithTheNextSession(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		reading, published, seenAt time.Time
		want                       bool
	}{
		{"Christmas, seen before the open", time.Date(2026, 12, 24, 18, 52, 0, 0, time.UTC),
			time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC), time.Date(2026, 12, 28, 14, 29, 0, 0, time.UTC), true},
		{"Christmas, seen after the first compute was due", time.Date(2026, 12, 24, 18, 52, 0, 0, time.UTC),
			time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC), time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC), false},
		{"ordinary weekend, seen after the first compute was due", time.Date(2026, 12, 18, 20, 50, 0, 0, time.UTC),
			time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC), time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC), false},
	} {
		r := gammaScheduleSnapshot(t, rpc.RegimeStatusOK, tc.reading, tc.published, false)
		if valid, covered, _, reason, _, _ := alertshadow.RegimeEvidence(r, tc.seenAt); !valid || covered != tc.want {
			t.Errorf("%s: valid=%v covered=%v (%s), want covered=%v", tc.name, valid, covered, reason, tc.want)
		}
	}
}

// A snapshot stored by a build that stamped no gamma due time keeps the
// verdict it was published with: it loads, and it reads as a genuine snapshot
// past its age bound, never as a malformed one.
func TestStoredGammaWithoutADueTimeKeepsItsAgeBound(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	r := regimeHoldSnapshot(t, now, func(r *rpc.RegimeSnapshotResult) {
		r.GammaZero.AsOf = &rpc.RegimeAsOfSummary{Time: time.Date(2026, 12, 24, 18, 52, 0, 0, time.UTC)}
		r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue, MaxAgeSeconds: rpc.RegimeSourceMaxAgeSeconds("gamma")}
	})
	stored := r
	stored.AuthorityHealth = nil
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := regimecore.DecodeSnapshotDocument(raw); err != nil {
		t.Fatalf("the stored snapshot no longer loads: %v", err)
	}
	if valid, covered, _, reason, _, _ := alertshadow.RegimeEvidence(r, now.Add(time.Minute)); !valid || covered {
		t.Fatalf("valid=%v covered=%v (%s), want a valid snapshot that is not covered", valid, covered, reason)
	}
}
