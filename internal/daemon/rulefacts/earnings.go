// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/earningsdates"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// EarningsHealth says how good the earnings dates of the held names are, and
// whether a gap degrades the evaluation.
func EarningsHealth(infos []rpc.EarningsInfo, now time.Time) (rpc.SourceHealth, bool) {
	status := rpc.SourceStatusOK
	degraded := false
	var lastFailure *rpc.SourceFailure
	var nextAttempt *time.Time
	var notes []string
	informational := map[string]struct{}{}
	for _, info := range infos {
		resolved := info.Status == rpc.EarningsStatusDate || info.Status == rpc.EarningsStatusTerminalNonReporting || info.Status == rpc.EarningsStatusNotApplicable
		definitive := earningsSingleSourceDefinitive(info)
		reason := info.Reason
		if strings.TrimSpace(reason) == "" {
			reason = info.Status
		}
		if info.Source == "unknown" || info.Stale || (!resolved && !((info.Status == rpc.EarningsStatusNoDatePublished || info.Status == rpc.EarningsStatusReported || info.Status == rpc.EarningsStatusUnsupportedSecurity) && definitive)) {
			degraded = true
			if strings.TrimSpace(reason) == "" {
				reason = "not_observed"
			}
			note := info.Symbol + ": " + reason
			if x := info.Expected; x != nil {
				// An expected window is part of the answer: the rules can
				// warn on it, and still have no date to pass on.
				note += fmt.Sprintf(" (expected %s to %s, from SEC filings)", x.From, x.To)
				if status == rpc.SourceStatusOK {
					status = rpc.SourceStatusPartial
				}
			} else {
				status = rpc.SourceStatusDegraded
			}
			notes = append(notes, note)
		} else if !resolved && definitive {
			// Policy: the primary vendor's definitive
			// no-date or unsupported verdict is accepted, and an unentitled
			// secondary provider is nonexistent for this decision. The gap is
			// disclosed per name in the notes; the health status stays ok so a
			// routine post-report gap cannot relabel the whole rulebook result
			// degraded. The affected name's rules still read unknown — the
			// row, not the source, carries the missing-date truth.
			notes = append(notes, info.Symbol+": "+reason+" (vendor definitive; disclosed gap)")
		} else if info.Reason == earnings.ReasonSingleSource && !definitive && status == rpc.SourceStatusOK {
			status = rpc.SourceStatusPartial
		}
		providers := info.Providers
		if info.Status == rpc.EarningsStatusTerminalNonReporting || info.Status == rpc.EarningsStatusNotApplicable {
			// No date is expected for an exempt name, so what a provider last
			// said about it is history, not an input issue.
			providers = nil
		}
		for _, provider := range providers {
			failure := provider.LastFailure
			// A permanently-unentitled provider is an account notice, never a
			// source failure: it must neither stamp LastFailure/NextAttempt nor
			// emit a per-symbol retained-issue note.
			if earnings.ProviderUnentitled(provider.Status, failure) {
				continue
			}
			if failure != nil && (lastFailure == nil || failure.FailedAt.After(lastFailure.FailedAt)) {
				copyFailure := *failure
				lastFailure = &copyFailure
				nextAttempt = earnings.CloneTimePointer(provider.NextAttempt)
			}
			if (resolved || definitive) && failure != nil {
				retry := "retry=scheduled"
				if !failure.Retryable {
					retry = "retry=daily"
				}
				note := fmt.Sprintf("retained provider issue: source=%s code=%s stage=%s %s", provider.Provider, failure.Code, failure.Stage, retry)
				informational[note] = struct{}{}
			}
		}
		if failure := func() *rpc.SourceFailure {
			if info.Identity == nil {
				return nil
			}
			return info.Identity.LastFailure
		}(); failure != nil && (lastFailure == nil || failure.FailedAt.After(lastFailure.FailedAt)) {
			copyFailure := *failure
			lastFailure = &copyFailure
			nextAttempt = earnings.CloneTimePointer(info.Identity.NextAttempt)
		}
		if resolved && info.Identity != nil && info.Identity.NotApplicable && info.Identity.LastFailure != nil {
			failure := info.Identity.LastFailure
			note := fmt.Sprintf("retained broker identity issue: code=%s stage=%s retry=scheduled", failure.Code, failure.Stage)
			informational[note] = struct{}{}
		}
	}
	infoNotes := make([]string, 0, len(informational))
	for note := range informational {
		infoNotes = append(infoNotes, note)
	}
	sort.Strings(infoNotes)
	notes = append(notes, infoNotes...)
	return rpc.SourceHealth{Source: "earnings", Status: status, AsOf: now, NextAttempt: nextAttempt, LastFailure: lastFailure, Notes: notes}, degraded
}

// earningsSingleSourceDefinitive reports that an active provider answered
// definitively and no reachable second opinion exists to contradict it: every
// other configured provider is either permanently unentitled (which policy
// treats as nonexistent) or in sustained refusal at the backoff cap. A peer
// that is merely transiently down still withholds the verdict, so a brief
// outage of an active feed cannot be laundered into a definitive answer.
func earningsSingleSourceDefinitive(info rpc.EarningsInfo) bool {
	if info.Status != rpc.EarningsStatusDate && info.Status != rpc.EarningsStatusNoDatePublished && info.Status != rpc.EarningsStatusReported && info.Status != rpc.EarningsStatusUnsupportedSecurity {
		return false
	}
	seenDefinitive := false
	for _, provider := range info.Providers {
		if provider.Provider != earnings.NasdaqProvider && provider.Provider != earnings.WSHProvider {
			return false
		}
		if provider.Status == rpc.EarningsStatusDate || provider.Status == rpc.EarningsStatusNoDatePublished || provider.Status == rpc.EarningsStatusUnsupportedSecurity {
			seenDefinitive = true
			continue
		}
		if earnings.ProviderUnentitled(provider.Status, provider.LastFailure) || earningsProviderInfoSustainedFailure(provider) {
			continue
		}
		return false
	}
	return seenDefinitive
}

func earningsProviderInfoSustainedFailure(provider rpc.EarningsProviderInfo) bool {
	if provider.Status != rpc.EarningsStatusTransportFailure && provider.Status != rpc.EarningsStatusFormatChange {
		return false
	}
	failure := provider.LastFailure
	if failure == nil {
		return false
	}
	if !failure.Retryable {
		return true
	}
	if provider.NextAttempt == nil || failure.FailedAt.IsZero() {
		return false
	}
	return provider.NextAttempt.Sub(failure.FailedAt) >= earnings.SourceRefusalRetryMax
}

// EquitySession tells whether a date is a US equity session, by weekday
// where the calendar does not reach.
func EquitySession(cal *marketcal.Calendar) earningsdates.IsSession {
	return func(day time.Time) bool {
		at := time.Date(day.Year(), day.Month(), day.Day(), 16, 30, 0, 0, marketcal.NewYork())
		session, err := cal.SessionAt(marketcal.MarketUSEquity, at)
		if err != nil {
			return earningsdates.Weekdays(day)
		}
		switch session.State {
		case marketcal.StateRegular, marketcal.StateEarlyClose:
			return true
		case marketcal.StateUnknown:
			return earningsdates.Weekdays(day)
		}
		return false
	}
}

// OverrideElapsed reports whether an override date is strictly before
// the current ET day. The day itself is not elapsed: an amc print is still
// ahead, and the window rules count it as one session inside the window.
func OverrideElapsed(date, nowET time.Time) bool {
	today := time.Date(nowET.Year(), nowET.Month(), nowET.Day(), 0, 0, 0, 0, nowET.Location())
	return date.Before(today)
}

// ParseOverride accepts "YYYY-MM-DD" or "YYYY-MM-DDTamc"/"Tbmo".
func ParseOverride(raw string, loc *time.Location) (risk.EarningsInput, bool) {
	tod := ""
	if date, half, found := strings.Cut(raw, "T"); found {
		half = strings.ToLower(strings.TrimSpace(half))
		if half == "amc" || half == "bmo" {
			tod = half
		}
		raw = date
	}
	d, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(raw), loc)
	if err != nil {
		return risk.EarningsInput{}, false
	}
	return risk.EarningsInput{Known: true, Date: d, TimeOfDay: tod}, true
}

// SessionsUntil counts US equity sessions from today to target inclusive,
// in ET; nil when the target is behind us or unreasonably far.
func SessionsUntil(cal *marketcal.Calendar, today time.Time, target time.Time) *int {
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, today.Location())
	end := time.Date(target.Year(), target.Month(), target.Day(), 0, 0, 0, 0, today.Location())
	if end.Before(start) {
		return nil
	}
	count := 0
	for d := start; !d.After(end) && count <= 40; d = d.AddDate(0, 0, 1) {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, d.Add(16*time.Hour+30*time.Minute))
		if err != nil {
			return nil
		}
		if session.State == marketcal.StateRegular || session.State == marketcal.StateEarlyClose {
			count++
		}
	}
	return &count
}
