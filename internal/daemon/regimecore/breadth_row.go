// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/rpc"
)

var breadthNotes = "S&P 500 constituent breadth, method constituent-fanout-50/200dma+nh-v3: 50- and 200-session SMA participation plus latest close versus the preceding 252 closes. Each measurement discloses its own coverage. Missing history is unavailable, not zero. Refresh follows the equity close plus a 35-minute settle pad. Existing 50-DMA bands are >55 green, 40–55 yellow, <40 red; eligibility requires <=38% for two sessions or <=30% on day one. Secondary breadth adds context without changing policy." + roleNote(rpc.RegimeIndicatorBreadth)

// BreadthRow is the breadth row of the reading, from the breadth
// engine's answer or the error it gave.
func BreadthRow(envelope *rpc.BreadthSPXResult, err error, now func() time.Time) rpc.RegimeBreadth {
	out := rpc.RegimeBreadth{Notes: breadthNotes}
	if err != nil {
		out.Status = rpc.RegimeStatusError
		return out
	}
	out.Envelope = *envelope

	// State on the envelope is the single source of truth — replaces
	// the pre-v0.27.3 side-channel that called s.breadth.IsRefreshing()
	// separately and tried to disambiguate (value==0 AND history==[])
	// heuristically. A warm refresh keeps the last good snapshot ranked
	// as ready and exposes progress through envelope.Refreshing.
	switch envelope.State {
	case rpc.BreadthStateComputing:
		out.Status = rpc.RegimeStatusComputing
		return out
	case rpc.BreadthStateCold:
		out.Status = rpc.RegimeStatusUnavailable
		return out
	}
	// "ready" and "degraded" both carry a populated envelope — degraded
	// means the engine serves its last-good snapshot while below-coverage
	// refreshes keep retrying, which is a freshness question, not a
	// missing-data one. The session check below stamps it stale when the
	// snapshot is genuinely behind.

	// The value is computed (not a live gateway tick). DerivedQuality
	// is the right shelf — it tags FreshnessClass=derived,
	// Confidence=estimate so renderers don't mistake this for a
	// firm-tick reading.
	out.ValueQuality = DerivedQuality(envelope.AsOf, envelope.Method)
	// Echo the five sub-fields onto the regime row so a consumer
	// doesn't have to dig into the nested envelope for the standard
	// breadth view that informs the band.
	out.PctAbove50DMA = envelope.PctAbove50DMA
	out.PctAbove200DMA = envelope.PctAbove200DMA
	out.NewHighsToday = envelope.NewHighsToday
	out.NewLowsToday = envelope.NewLowsToday
	out.NetNewHighsPct = envelope.NetNewHighsPct
	out.Status = rpc.RegimeStatusOK
	// Staleness is session-based. A Friday close remains current
	// through the weekend and until Monday's post-close refresh window;
	// the wall-clock AsOf is only a fallback for older envelopes that
	// predate SessionKey on the wire.
	if BreadthStale(envelope, now()) {
		out.Status = rpc.RegimeStatusStale
	}
	return out
}

func BreadthStale(envelope *rpc.BreadthSPXResult, now time.Time) bool {
	if envelope == nil {
		return true
	}
	if envelope.SessionKey != "" {
		return envelope.SessionKey != spx.CompletedSessionKey(now)
	}
	return now.Sub(envelope.AsOf) > 30*time.Hour
}

// DerivedQuality builds a Quality for a value computed from historical
// bars (e.g. a 50-day SMA or a 252-bar max). The freshness class is
// "derived" because the value reflects the most recent close anchoring
// the bar fetch, not a live tick; confidence is "estimate" — a fallback
// when a firm tick was unavailable or always-derived by methodology.
func DerivedQuality(at time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceEstimate,
		Source:         source,
	}
}
