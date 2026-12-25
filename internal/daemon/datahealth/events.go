// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func EventRow(id, name, provider, kind string, health rpc.SourceHealth, now time.Time, affects ...string) rpc.DataSourceHealth {
	row := rpc.UnknownDataSource(id, name, provider, kind, affects...)
	row.CheckedAt, row.SourceAt = now, health.AsOf
	row.SourceTimeKind = "producer_observation"
	row.ValidUntil = now.Add(ObservationValidity)
	row.Failure = health.LastFailure
	row.Action = "Observed automatically"
	if health.NextAttempt != nil {
		row.NextAttempt = *health.NextAttempt
		row.Action = "Producer retry scheduled"
	}
	row.DerivedFrom = slices.Clone(health.DerivedFrom)
	row.Applicability = health.Applicability
	if health.RefreshState == rpc.SourceRefreshNotDue {
		row.CadenceState = "not_due"
	}
	if health.RefreshState == rpc.SourceRefreshPending {
		row.CadenceState = "pending"
	}
	switch health.Status {
	case "ok", "current", "available", "ready":
		row.State, row.Receiving = "current", "Current"
	case "inactive", "not_relevant":
		row.State, row.Receiving, row.Required = "not_relevant", "Not needed", false
	case "unavailable", "error", "failed", "mismatch":
		row.State, row.Receiving = "unavailable", "Unavailable"
	case "partial", "degraded", "stale", "overdue", "pending", "computing", "backfilling":
		row.State, row.Receiving = "limited", strings.ReplaceAll(health.Status, "_", " ")
	default:
		row.State, row.Receiving = "unknown", "Health unverified"
	}
	switch row.State {
	case "current":
		row.Availability = "available"
	case "unavailable":
		row.Availability = "unavailable"
	case "limited":
		row.Availability = "limited"
	default:
		row.Availability = "unknown"
	}
	if !health.AsOf.IsZero() && (row.State == "current" || row.State == "limited") {
		row.ReceivedAt = health.AsOf
	}
	if health.RefreshState == rpc.SourceRefreshNotDue && row.State == "current" && health.LastFailure == nil {
		row.State, row.Receiving = "not_due", "As scheduled"
	}
	if health.RefreshState == rpc.SourceRefreshPending && row.State == "current" {
		row.State, row.Receiving = "limited", "Computing · prior context"
	}
	if row.State == "current" && health.LastFailure != nil {
		row.State, row.Receiving = "limited", "Prior data · latest refresh failed"
	}
	if health.LastFailure != nil {
		row.Availability = "unavailable"
	}
	if row.State == "current" && health.MaxAgeSeconds > 0 && health.AgeSeconds > health.MaxAgeSeconds {
		row.State, row.Receiving = "limited", "Stale producer observation"
		row.Availability = "unknown"
	}
	if row.State == "limited" || row.State == "unavailable" {
		row.ProblemIDs = []string{id}
	}
	if health.Applicability == "not_relevant" {
		// The scope waives the need, not the provider facts: availability,
		// failure and any real receipt stay as observed, but add no concern.
		row.State, row.Receiving, row.Required = "not_relevant", "Not needed for the current scope", false
		row.ProblemIDs = nil
	}
	return row
}

// haltsWatched reports whether US equities can trade at the
// instant: any phase of the US stock trade day, which since 2026-12-06
// includes the night session from 21:00 New York. Outside it no halt can
// matter, so a stale or failing halts feed is not due (Nasdaq's feed goes
// quiet on a Saturday). The
// five minutes before a night session count too: the exchanges declare
// corporate-action halts for the night at about 20:55. A calendar that
// cannot vouch for the instant keeps it watched.
func haltsWatched(at time.Time) bool {
	cal := marketcal.New()
	phase, _, known := cal.USEquityPhaseAt(at)
	if !known || phase != marketcal.PhaseClosed {
		return true
	}
	next, _, known := cal.USEquityPhaseAt(at.Add(5 * time.Minute))
	return known && next == marketcal.PhaseOvernight
}

// RecordEvents records the health of every market-event source. Inventory
// belongs to the broker session it was read in.
func (state *Ledger) RecordEvents(result rpc.MarketEventsResult, session broker.Session, binding broker.SessionBinding, clock func() time.Time) {
	for _, health := range result.SourceHealth {
		row := EventRow("events:"+health.Source, strings.ReplaceAll(health.Source, "_", " "), "Canary market events", "market_events", health, result.AsOf, "Market-event assessment")
		for i := range row.DerivedFrom {
			row.DerivedFrom[i] = "events:" + row.DerivedFrom[i]
		}
		if health.MaxAgeSeconds > 0 {
			row.ValidUntil = result.AsOf.Add(time.Duration(health.MaxAgeSeconds) * time.Second)
			if health.Source == "borrow_inventory" && !health.AsOf.IsZero() {
				row.ValidUntil = health.AsOf.Add(time.Duration(health.MaxAgeSeconds) * time.Second)
			}
		}
		if health.Source == "trading_halts" && (row.State == "limited" || row.State == "unavailable") && !haltsWatched(result.AsOf) {
			row.State, row.Receiving, row.CadenceState = "not_due", "Not needed while US markets are closed", "not_due"
			row.ProblemIDs = nil
		}
		if health.Source == "borrow_inventory" {
			if session == nil || !session.Current(binding) || session.Health().BackendDown {
				row.State, row.Availability, row.Receiving = "unknown", "unknown", "Previous session observation"
				row.ProblemIDs = nil
			}
			state.record(row, session, binding, true, clock())
		} else {
			state.record(row, nil, broker.SessionBinding{}, false, clock())
		}
	}
}
