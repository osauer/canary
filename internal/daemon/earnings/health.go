// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	HealthSourceID = "earnings:nasdaq"
	// ReleaseListSourceID is the row of the published list of past releases.
	ReleaseListSourceID = "earnings:release_list"
)

// earningsProviderHealth summarises one provider across every followed name.
type earningsProviderHealth struct {
	attempts      int
	lastAttempt   ProviderAttempt
	lastAnswer    time.Time
	retainedDates bool
}

// earningsHealthSummary summarises Nasdaq and optional entitled IBKR WSH
// across every followed name.
type earningsHealthSummary struct {
	nasdaq                      earningsProviderHealth
	wsh                         earningsProviderHealth
	wshConfigured               bool
	wshEntitledAttempts         int
	attemptedSymbols            int
	allSymbolsAnswered          bool
	anyUncoveredPastFreshWindow bool
	uncoveredFailure            *ProviderAttempt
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

// stillFollowed reports an attempt of a name that is still asked about: a
// followed name is asked again when its next attempt is due, so one that
// stayed due for a day belongs to a name no longer held or no longer
// reporting.
func stillFollowed(attempt ProviderAttempt, now time.Time) bool {
	return !attempt.AttemptedAt.IsZero() && (attempt.NextAttempt == nil || now.Sub(*attempt.NextAttempt) <= FreshWindow)
}

func observeProviderAttempt(h *earningsProviderHealth, ps ProviderState, now time.Time) time.Time {
	h.attempts++
	if ps.LastAttempt.CompletedAt.After(h.lastAttempt.CompletedAt) {
		h.lastAttempt = ps.LastAttempt
	}
	var symAnswer time.Time
	if earningsAnswered(ps.LastAttempt.Status) {
		symAnswer = ps.LastAttempt.CompletedAt
		if symAnswer.After(h.lastAnswer) {
			h.lastAnswer = symAnswer
		}
	}
	if good := ps.LastGood; good != nil {
		if good.ObservedAt.After(symAnswer) {
			symAnswer = good.ObservedAt
		}
		if good.ObservedAt.After(h.lastAnswer) {
			h.lastAnswer = good.ObservedAt
		}
		if !now.Before(good.ObservedAt) && now.Sub(good.ObservedAt) <= earningsTTL {
			h.retainedDates = true
		}
	}
	return symAnswer
}

func (c *Cache) healthSummary(now time.Time) earningsHealthSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := earningsHealthSummary{
		wshConfigured:      c.secondaryFetch != nil && c.secondaryProvider == WSHProvider,
		allSymbolsAnswered: true,
	}
	for _, state := range c.symbols {
		var symAttempted, symAnswered bool
		var symLastAnswer time.Time
		var symFailure *ProviderAttempt

		if ns, ok := state.Providers[NasdaqProvider]; ok && stillFollowed(ns.LastAttempt, now) {
			symAttempted = true
			ans := observeProviderAttempt(&s.nasdaq, ns, now)
			if ans.After(symLastAnswer) {
				symLastAnswer = ans
			}
			if earningsAnswered(ns.LastAttempt.Status) {
				symAnswered = true
			} else {
				attempt := ns.LastAttempt
				symFailure = &attempt
			}
		}
		if ws, ok := state.Providers[WSHProvider]; ok && stillFollowed(ws.LastAttempt, now) &&
			!ProviderUnentitled(ws.LastAttempt.Status, ws.LastAttempt.LastFailure) {
			symAttempted = true
			s.wshEntitledAttempts++
			ans := observeProviderAttempt(&s.wsh, ws, now)
			if ans.After(symLastAnswer) {
				symLastAnswer = ans
			}
			if earningsAnswered(ws.LastAttempt.Status) {
				symAnswered = true
			} else {
				attempt := ws.LastAttempt
				symFailure = &attempt
			}
		}
		if !symAttempted {
			continue
		}
		s.attemptedSymbols++
		if !symAnswered {
			s.allSymbolsAnswered = false
			if symLastAnswer.IsZero() || now.Sub(symLastAnswer) > FreshWindow {
				s.anyUncoveredPastFreshWindow = true
			}
			if symFailure != nil && (s.uncoveredFailure == nil || symFailure.CompletedAt.After(s.uncoveredFailure.CompletedAt)) {
				s.uncoveredFailure = symFailure
			}
		}
	}
	return s
}

func nasdaqRefusalPrefix(h earningsProviderHealth) string {
	if !h.lastAnswer.IsZero() {
		return "No answer from Nasdaq since " + h.lastAnswer.UTC().Format(time.RFC3339)
	}
	return "No answer from Nasdaq yet"
}

// DataHealth is the earnings-date source's row. Dates are refreshed
// daily, so a refusal inside that cadence leaves what is served current and
// only names the refusal; past it the row is a source concern unless an
// entitled IBKR Wall Street Horizon subscription is answering for every
// followed name. A row that stays a concern says when the published list
// gives held names an expected window instead: that is less than a date.
func DataHealth(cache *Cache, releases *ReleaseList, now time.Time) rpc.DataSourceHealth {
	row := providerHealth(cache, now)
	if releases == nil || len(row.ProblemIDs) == 0 {
		return row
	}
	list := releases.health()
	if list.expected == 0 {
		return row
	}
	row.State, row.Availability = "limited", "limited"
	row.Receiving = "Published dates missing · using expected dates from SEC filings"
	row.Detail += ". " + list.coverage()
	return row
}

// ReleaseListHealth is the row of the published list of past releases. The
// list is needed only while a held US name has no current published date.
func ReleaseListHealth(releases *ReleaseList, now time.Time) rpc.DataSourceHealth {
	row := rpc.UnknownDataSource(ReleaseListSourceID, "Expected earnings dates", "SEC filings", "public_source", "Earnings rules without a published date")
	row.CheckedAt, row.ValidUntil = now, now.Add(time.Minute)
	row.Action = "Canary asks for the list again automatically"
	var list releaseListHealth
	if releases != nil {
		list = releases.health()
	}
	if list.wanted == 0 {
		row.State, row.Receiving, row.Availability, row.Required = "not_due", "Not needed; published dates are used", "unknown", false
		return row
	}
	row.ReceivedAt, row.NextAttempt = list.builtAt, list.next
	switch {
	case !list.present && !list.failed:
		row.State, row.Receiving, row.Availability = "not_due", "First list on its way", "unknown"
		return row
	case !list.usable:
		row.State, row.Receiving, row.Availability = "unavailable", "No list yet", "unavailable"
		if list.present {
			row.Receiving = "List too old to use"
		}
		row.ProblemIDs = []string{row.ID}
		return row
	}
	row.Availability = "available"
	row.Detail = list.coverage() + ". It can raise a watch, never a pass"
	row.State, row.Receiving = "current", "Filings through "+list.filingsThrough
	if list.overdue {
		row.State, row.Receiving = "limited", "Filings through "+list.filingsThrough+" · no newer list"
		row.ProblemIDs = []string{row.ID}
	}
	return row
}

func providerHealth(cache *Cache, now time.Time) rpc.DataSourceHealth {
	row := rpc.UnknownDataSource(HealthSourceID, "Earnings dates", "Nasdaq", "public_source", "Earnings rule and entry checks")
	row.CheckedAt, row.ValidUntil = now, now.Add(time.Minute)
	row.Action = "Canary refreshes this source automatically"
	if cache == nil {
		return row
	}
	s := cache.healthSummary(now)
	if s.attemptedSymbols == 0 {
		row.State, row.Receiving, row.Availability = "not_due", "No followed name needs a date yet", "unknown"
		return row
	}
	if s.wshEntitledAttempts > 0 {
		receivedAt := s.nasdaq.lastAnswer
		if s.wsh.lastAnswer.After(receivedAt) {
			receivedAt = s.wsh.lastAnswer
		}
		if !receivedAt.IsZero() {
			row.ReceivedAt = receivedAt
		}
		if s.allSymbolsAnswered {
			row.State, row.Receiving, row.Availability = "current", "Current", "available"
			nasdaqFailing := s.nasdaq.attempts > 0 && !earningsAnswered(s.nasdaq.lastAttempt.Status)
			switch {
			case nasdaqFailing:
				row.Provider = "IBKR WSH"
				if s.wsh.lastAttempt.NextAttempt != nil {
					row.NextAttempt = *s.wsh.lastAttempt.NextAttempt
				}
				row.Detail = nasdaqRefusalPrefix(s.nasdaq) + "; IBKR Wall Street Horizon is serving earnings dates"
			case s.nasdaq.attempts > 0:
				row.Provider = "Nasdaq, IBKR WSH"
				if s.nasdaq.lastAttempt.NextAttempt != nil {
					row.NextAttempt = *s.nasdaq.lastAttempt.NextAttempt
				}
			default:
				row.Provider = "IBKR WSH"
				if s.wsh.lastAttempt.NextAttempt != nil {
					row.NextAttempt = *s.wsh.lastAttempt.NextAttempt
				}
			}
			return row
		}
		row.Provider = "Nasdaq, IBKR WSH"
		last := s.wsh.lastAttempt
		if s.uncoveredFailure != nil {
			last = *s.uncoveredFailure
		}
		if last.NextAttempt != nil {
			row.NextAttempt = *last.NextAttempt
		}
		if s.nasdaq.attempts > 0 && !earningsAnswered(s.nasdaq.lastAttempt.Status) {
			row.Detail = nasdaqRefusalPrefix(s.nasdaq) + "; IBKR Wall Street Horizon refresh also failed"
		} else {
			row.Detail = "IBKR Wall Street Horizon refresh failed"
		}
		if !s.anyUncoveredPastFreshWindow {
			row.State, row.Receiving, row.Availability = "current", "Current · latest refresh failed", "available"
			return row
		}
		row.ProblemIDs = []string{row.ID}
		row.Availability = "unavailable"
		row.State, row.Receiving = "unavailable", "Refresh failing"
		if s.nasdaq.retainedDates || s.wsh.retainedDates {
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

	h := s.nasdaq
	last := h.lastAttempt
	if !h.lastAnswer.IsZero() {
		row.ReceivedAt = h.lastAnswer
	}
	if last.NextAttempt != nil {
		row.NextAttempt = *last.NextAttempt
	}
	if earningsAnswered(last.Status) && s.allSymbolsAnswered {
		row.State, row.Receiving, row.Availability = "current", "Current", "available"
		return row
	}
	if s.uncoveredFailure != nil {
		last = *s.uncoveredFailure
		if last.NextAttempt != nil {
			row.NextAttempt = *last.NextAttempt
		}
	}
	row.Detail = nasdaqRefusalPrefix(h) + "; Canary asks less often while it refuses"
	if !h.lastAnswer.IsZero() && now.Sub(h.lastAnswer) <= FreshWindow && !s.anyUncoveredPastFreshWindow {
		row.State, row.Receiving, row.Availability = "current", "Current · latest refresh failed", "available"
		return row
	}
	row.ProblemIDs = []string{row.ID}
	row.Availability = "unavailable"
	row.State, row.Receiving = "unavailable", "Refresh failing"
	if h.retainedDates {
		row.State, row.Receiving = "limited", "Prior dates · refresh failing"
	}
	if s.wshConfigured {
		row.Action = "Canary retries Nasdaq automatically; enabling the optional IBKR Wall Street Horizon subscription supplies broker earnings dates while Nasdaq refuses"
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
