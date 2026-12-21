// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

const earningsHealthSourceID = "earnings:nasdaq"

// earningsProviderHealth summarises one provider across every followed name.
type earningsProviderHealth struct {
	attempts      int
	lastAttempt   earningsProviderAttempt
	lastAnswer    time.Time
	retainedDates bool
}

// earningsAnswered reports an attempt in which the provider answered: a date,
// or its typed verdict that it has none or does not cover the security.
func earningsAnswered(status string) bool {
	switch status {
	case rpc.EarningsStatusDate, rpc.EarningsStatusNoDatePublished, rpc.EarningsStatusUnsupportedSecurity:
		return true
	}
	return false
}

func (c *earningsCache) providerHealth(provider string, now time.Time) earningsProviderHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	var h earningsProviderHealth
	for _, state := range c.symbols {
		ps, ok := state.Providers[provider]
		if !ok || ps.LastAttempt.AttemptedAt.IsZero() {
			continue
		}
		h.attempts++
		if ps.LastAttempt.CompletedAt.After(h.lastAttempt.CompletedAt) {
			h.lastAttempt = ps.LastAttempt
		}
		if earningsAnswered(ps.LastAttempt.Status) && ps.LastAttempt.CompletedAt.After(h.lastAnswer) {
			h.lastAnswer = ps.LastAttempt.CompletedAt
		}
		if good := ps.LastGood; good != nil {
			if good.ObservedAt.After(h.lastAnswer) {
				h.lastAnswer = good.ObservedAt
			}
			if !now.Before(good.ObservedAt) && now.Sub(good.ObservedAt) <= earningsTTL {
				h.retainedDates = true
			}
		}
	}
	return h
}

// earningsDataHealth is the earnings-date source's row. Dates are refreshed
// daily, so a refusal inside that cadence leaves what is served current and
// only names the refusal; past it the row is a source concern, which the
// status projection turns into an alert.
func earningsDataHealth(cache *earningsCache, now time.Time) rpc.DataSourceHealth {
	row := unknownDataSource(earningsHealthSourceID, "Earnings dates", "Nasdaq", "public_source", "Earnings rule and entry checks")
	row.CheckedAt, row.ValidUntil = now, now.Add(dataHealthObservationValidity)
	row.Action = "Canary refreshes this source automatically"
	if cache == nil {
		return row
	}
	h := cache.providerHealth(earningsNasdaqProvider, now)
	if h.attempts == 0 {
		row.State, row.Receiving, row.Availability = "not_due", "No followed name needs a date yet", "unknown"
		return row
	}
	last := h.lastAttempt
	if !h.lastAnswer.IsZero() {
		row.ReceivedAt = h.lastAnswer
	}
	if last.NextAttempt != nil {
		row.NextAttempt = *last.NextAttempt
	}
	if earningsAnswered(last.Status) {
		row.State, row.Receiving, row.Availability = "current", "Current", "available"
		return row
	}
	since := "No answer from Nasdaq yet"
	if !h.lastAnswer.IsZero() {
		since = "No answer from Nasdaq since " + h.lastAnswer.UTC().Format(time.RFC3339)
	}
	row.Detail = since + "; Canary asks less often while it refuses"
	if !h.lastAnswer.IsZero() && now.Sub(h.lastAnswer) <= earningsFreshWindow {
		row.State, row.Receiving, row.Availability = "current", "Current · latest refresh failed", "available"
		return row
	}
	row.ProblemIDs = []string{row.ID}
	row.Availability = "unavailable"
	row.State, row.Receiving = "unavailable", "Refresh failing"
	if h.retainedDates {
		row.State, row.Receiving = "limited", "Prior dates · refresh failing"
	}
	if last.LastFailure != nil {
		failure := *last.LastFailure
		row.Failure = &failure
		if !failure.Retryable {
			row.Action = "Canary keeps retrying, but this rejection needs a publisher or Canary change to clear"
		}
	}
	return row
}
