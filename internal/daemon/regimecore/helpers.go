// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"errors"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	FREDSeriesCP3M    = "RIFSPPFAAD90NB"
	FREDSeriesTBill3M = "DTB3"
)

// RowPolicy is one row's classification + confirmation-policy output:
// the post-hysteresis band the row serves, plus the eligibility and
// freshness verdicts that decide whether a red may confirm stress.
type RowPolicy struct {
	Band        string
	Eligibility *rpc.RegimeEligibility
	Freshness   *rpc.RegimeFreshness
	HeldAt      time.Time
	Held        bool
	ExitHeld    bool
}

func normSym(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// FirmTickQuality builds a Quality for a value that came directly from
// a gateway tick. FreshnessClass tracks live vs frozen based on the
// data-type the gateway labelled the subscription with; Confidence is
// "firm" because the value is a direct gateway measurement (not
// computed from history or a model).
//
// AsOf carries observedAt, the instant the tick arrived, so a live
// subscription that has gone quiet reads as a growing age rather than as
// snapshot-build time. Two inputs are refused rather than served: a zero
// observedAt, which would otherwise have to be invented, and a stamp ahead of
// the daemon clock, which is untrusted broker-adjacent data. Both leave AsOf
// zero, which regimeTickQualityClass reads as unusable — absent provenance
// keeps the conservative treatment instead of claiming a fresh observation.
//
// now must be read when the quality is built, not when the fetcher started: a
// tick arrives during the several-second subscribe window that follows, so an
// earlier clock makes every live observation look future-dated and every
// served as_of collapses to zero.
func FirmTickQuality(observedAt, now time.Time, dataType, source string) *rpc.Quality {
	cls := rpc.FreshnessLive
	if !rpc.IsLiveDataType(dataType) {
		cls = rpc.FreshnessFrozen
	}
	if observedAt.After(now) {
		observedAt = time.Time{}
	}
	return &rpc.Quality{
		AsOf:           observedAt,
		FreshnessClass: cls,
		Confidence:     rpc.ConfidenceFirm,
		Source:         source,
	}
}

// HistoryBarAsOf is the bar's own time, else its date, else fallback.
func HistoryBarAsOf(bar ibkrlib.HistoricalBar, fallback time.Time) time.Time {
	if !bar.Time.IsZero() {
		return bar.Time
	}
	raw := strings.TrimSpace(bar.Date)
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t
		}
	}
	return fallback
}

// HistoryBarSessionDate returns the bar's trading-session date label as
// YYYY-MM-DD. The HMDS Date string is authoritative (it is the session
// label as the gateway reported it); the date of bar.Time in its own
// location is the fallback. No zone conversion happens here — shifting
// a UTC-midnight stamp into market time would relabel the bar onto the
// prior NY date. "" means unlabelable.
func HistoryBarSessionDate(bar ibkrlib.HistoricalBar) string {
	raw := strings.TrimSpace(bar.Date)
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t.Format("2006-01-02")
		}
	}
	if !bar.Time.IsZero() {
		return bar.Time.Format("2006-01-02")
	}
	return ""
}

// GammaOperationalCadence separates process continuity from trading
// rankability. A prior-session result can be the expected last completed
// compute before the next options session while remaining context-only for
// regime confirmation.
func GammaOperationalCadence(env *rpc.GammaZeroSPXResult, now time.Time) string {
	if env == nil || env.Result == nil || env.Result.AsOf.IsZero() {
		return rpc.DataCadenceNoLastGood
	}
	completedDate, current, ok := LastCompletedOptionsSession(now)
	if !ok {
		return rpc.DataCadenceUnknown
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return rpc.DataCadenceUnknown
	}
	resultDate := env.Result.AsOf.In(ny).Format("2006-01-02")
	switch {
	case resultDate < completedDate:
		return rpc.DataCadenceMissedSession
	case resultDate > completedDate:
		return rpc.DataCadenceCurrent
	case current.IsOpen:
		return rpc.DataCadenceMissedSession
	default:
		return rpc.DataCadenceNotDue
	}
}

// GammaPublicationWindow bounds how long after the options open a
// last-completed-session gamma result may still be the newest that exists.
// A current-session compute takes about nine minutes; 30 minutes covers a slow
// open (contention, cold cache, pacing) including one retry, and the served
// result cannot confirm anything for the whole window, so the only cost of the
// bound is how long a hung or never-kicked compute stays invisible.
const GammaPublicationWindow = 30 * time.Minute

// GammaPublicationPending reports whether the served result is the immediately
// prior completed options session while a current-session compute is in flight
// inside the bounded window that opens with the session. It mirrors
// spx.PublicationPending: the typed in-flight marker is required, so a compute
// that never started — or one that hung past the deadline — is overdue rather
// than pending.
func GammaPublicationPending(env *rpc.GammaZeroSPXResult, now time.Time) bool {
	if env == nil || env.Result == nil || env.Result.AsOf.IsZero() || !env.Refreshing {
		return false
	}
	completedDate, current, ok := LastCompletedOptionsSession(now)
	if !ok || !current.IsOpen || current.Open.IsZero() {
		return false
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return false
	}
	if env.Result.AsOf.In(ny).Format("2006-01-02") != completedDate {
		return false
	}
	return !now.Before(current.Open) && now.Before(current.Open.Add(GammaPublicationWindow))
}

// LastCompletedOptionsSession is LastCompletedMarketSession for US options.
func LastCompletedOptionsSession(now time.Time) (string, marketcal.Session, bool) {
	return LastCompletedMarketSession(now, marketcal.MarketUSOptions)
}

// LastCompletedMarketSession returns the date of market's last completed
// session and the calendar entry for now's date, which may be a closed day. ok
// is false outside calendar coverage.
func LastCompletedMarketSession(now time.Time, market marketcal.Market) (string, marketcal.Session, bool) {
	completed, current, ok := LastCompletedMarketSessionWindow(now, market)
	return completed.Date, current, ok
}

// LastCompletedMarketSessionWindow is LastCompletedMarketSession with the
// completed session's own open/close window, for callers that must compare
// against the session boundary rather than the calendar date.
func LastCompletedMarketSessionWindow(now time.Time, market marketcal.Market) (marketcal.Session, marketcal.Session, bool) {
	if now.IsZero() {
		now = time.Now()
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	current, err := cal.SessionAt(market, now)
	if err != nil || current.State == marketcal.StateUnknown {
		return marketcal.Session{}, current, false
	}
	loc, err := time.LoadLocation(current.Timezone)
	if err != nil {
		return marketcal.Session{}, current, false
	}
	local := now.In(loc)
	for offset := range 10 {
		day := local.AddDate(0, 0, -offset)
		at := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, loc)
		session, sessionErr := cal.SessionAt(market, at)
		if sessionErr != nil || session.State == marketcal.StateUnknown {
			return marketcal.Session{}, current, false
		}
		if (session.State == marketcal.StateRegular || session.State == marketcal.StateEarlyClose) &&
			!session.Close.IsZero() && !session.Close.After(now) {
			return session, current, true
		}
	}
	return marketcal.Session{}, current, false
}

// ValidateSnapshotPublication refuses an identity with any part missing.
func ValidateSnapshotPublication(publication SnapshotPublication) error {
	if publication.Revision <= 0 || publication.PublishedAt.IsZero() || publication.Fingerprint.Key == "" || publication.Fingerprint.Version == "" {
		return errors.New("regime snapshot publication identity is incomplete")
	}
	return nil
}

// HasAnySnapshotPublicationIdentity reports whether any part of an identity is
// set, which tells a partial one from none.
func HasAnySnapshotPublicationIdentity(publication SnapshotPublication) bool {
	return publication.Revision != 0 || !publication.PublishedAt.IsZero() ||
		publication.Fingerprint.Version != "" || publication.Fingerprint.Key != ""
}
