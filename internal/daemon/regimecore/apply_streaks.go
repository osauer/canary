// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ApplyStreaks classifies every row of the reading: its band with the
// red-exit hysteresis, its streak, its freshness by its own schedule and
// whether it may confirm. It ticks and latches streaks, which may be nil.
func ApplyStreaks(res *rpc.RegimeSnapshotResult, streaks *StreakStore) map[string]RowPolicy {
	policies := make(map[string]RowPolicy, len(StreakIndicators))
	if res == nil {
		return policies
	}
	now := marketcal.NYTime(res.AsOf)
	if res.AsOf.IsZero() {
		now = NYDateNow()
	}
	for _, ind := range StreakIndicators {
		key := ind.Key()
		band, value := ind.BandAndValue(res)
		display := ind.DisplayBand(res)
		// Red-exit hysteresis: a red streak holds until the indicator's
		// exit threshold clears, so boundary wobble can't flap the band
		// (and reset the streak) at the entry threshold.
		held := false
		if streaks != nil && band != "" && band != "red" &&
			streaks.PrevBand(key) == "red" && ind.ExitHoldsRed(res) {
			band = "red"
			held = true
		}
		if held || (display != "" && band == "red") {
			display = "red"
		}
		fresh := ind.Fresh(res, now)
		freshnessClass := rpc.RegimeFreshnessOverdue
		if fresh {
			freshnessClass = rpc.RegimeFreshnessFresh
		}
		switch key {
		case rpc.RegimeIndicatorVIXTerm:
			freshnessClass = VIXTermCadenceClass(res, now)
		case rpc.RegimeIndicatorVolOfVol:
			freshnessClass = VolOfVolCadenceClass(res, now)
		case rpc.RegimeIndicatorUSDJPY:
			freshnessClass = USDJPYCadenceClass(res, now)
		case rpc.RegimeIndicatorGammaZero:
			freshnessClass = GammaCadenceClass(res, now)
		case rpc.RegimeIndicatorBreadth:
			freshnessClass = BreadthCadenceClass(res, now)
		}
		// A session may only be banked from evidence that is current under the
		// indicator's own schedule. Persistence is the gate that stops one
		// reading from confirming stress, so a row measured off its cadence —
		// a mixed-vintage VIX/VIX3M ratio pre-open, a closed-venue FX tick —
		// must not spend a session toward it. Freezing here rather than in
		// bandAndValue keeps the band and its hysteresis hold on display;
		// gammaZeroStreaks has always done the same thing one layer up.
		tickBand := band
		if freshnessClass != rpc.RegimeFreshnessFresh {
			tickBand = ""
		}
		var streak *rpc.StreakInfo
		if streaks != nil {
			streak = streaks.Tick(key, value, tickBand, now)
			if band == "" {
				// Freeze the persisted counter internally, but do not attach a
				// stale prior-band streak to today's unranked row. JSON/MCP
				// consumers otherwise read "status:error" beside "streak:green",
				// which looks like usable evidence when it is only historical
				// memory.
				ind.AttachStreak(res, nil)
			} else {
				ind.AttachStreak(res, streak)
			}
		}
		freshness := &rpc.RegimeFreshness{
			Class:         freshnessClass,
			MaxAgeSeconds: rpc.RegimeSourceMaxAgeSeconds(rpc.RegimeIndicatorCluster(key)),
		}
		switch key {
		case rpc.RegimeIndicatorVolOfVol:
			freshness.NextDueAt = VolOfVolNextDue(res, now)
		case rpc.RegimeIndicatorGammaZero:
			freshness.NextDueAt = GammaNextDue(res, now)
		}
		// A reading may change only because the measured thing changed. When
		// the row's banding inputs are absent — the market is shut, or TWS
		// has lost its link to IBKR — nothing about the market is known to
		// have moved, and recomputing from whichever partial inputs survived
		// turns a known unknown into a false reading. Measured over the
		// a fortnight, substituting daily closes for a missing
		// SPY tick would have banded yellow where the live tape read red in
		// 94 of 131 cycles, always understating credit stress. So hold the
		// last measured band instead. The row keeps its own error status, so
		// data_quality still names the lane and the outage stays visible.
		var (
			heldAt   time.Time
			bandHeld bool
		)
		if display == "" && streaks != nil {
			if prev := streaks.PrevBand(key); prev != "" {
				display, bandHeld, heldAt = prev, true, streaks.PrevBandAt(key)
			}
		}
		var elig *rpc.RegimeEligibility
		if display == "red" && !bandHeld {
			sessions := 1
			latched := false
			if streak != nil && streak.Band == "red" {
				sessions = streak.Sessions
			} else if streaks != nil {
				if prev := streaks.Get(key); prev != nil && prev.Band == "red" {
					sessions = prev.Sessions
				}
			}
			if streaks != nil {
				latched = streaks.Latched(key)
			}
			elig = rpc.EvaluateRegimeEligibility(rpc.RegimeEligibilityInput{
				Indicator:      key,
				Band:           "red",
				Depth:          ind.Depth(res),
				StreakSessions: sessions,
				Fresh:          fresh,
				FreshnessClass: freshnessClass,
				Latched:        latched,
			})
			if elig != nil && elig.Eligible && streaks != nil && band == "red" {
				streaks.Latch(key)
			}
		} else if display == "red" && streaks != nil && streaks.Latched(key) {
			// A held band never confirms, but a red that had confirmed before
			// its input went dark says so, so the lifecycle cannot read the
			// outage as a calmer market.
			elig = &rpc.RegimeEligibility{Latched: true, Reasons: []string{rpc.RegimeEligibilityInputUnavailable}}
		}
		policies[key] = RowPolicy{Band: display, Eligibility: elig, Freshness: freshness, HeldAt: heldAt, Held: bandHeld, ExitHeld: held}
	}
	return policies
}

// roleNote is the role sentence a co-sign row carries beside its own
// confirmation gate. It reads the one role list (rpc.RegimeIndicatorRole).
func roleNote(indicator string) string {
	if rpc.RegimeIndicatorRole(indicator) != rpc.RegimeRoleCoSign {
		return ""
	}
	witnesses := rpc.RegimeWitnessNames()
	return " This row is a co-sign: an eligible red counts toward confirmed stress only while a stress witness stands (" +
		strings.Join(witnesses[:len(witnesses)-1], ", ") + ", or " + witnesses[len(witnesses)-1] + "), and by itself it opens no warning."
}
