// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/earnings"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	daemonStateScope             = "daemon"
	fredSeriesCP3M               = "RIFSPPFAAD90NB"
	fredSeriesTBill3M            = "DTB3"
	gammaPublicationWindow       = 30 * time.Minute
	marketAuthorityWriteAttempts = 4
	sourceRefusalRetry           = earnings.SourceRefusalRetry
	sourceRefusalRetryMax        = earnings.SourceRefusalRetryMax
)

func sourceRefusalBackoff(previousWait time.Duration) time.Duration {
	return earnings.SourceRefusalBackoff(previousWait)
}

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

type regimeRowPolicy = RowPolicy

func normSym(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func newYorkLocation() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	return loc
}

func nySessionKey(now time.Time) string {
	if loc, err := time.LoadLocation("America/New_York"); err == nil {
		return now.In(loc).Format("2006-01-02")
	}
	return now.UTC().Format("2006-01-02")
}

func firmTickQuality(observedAt, now time.Time, dataType, source string) *rpc.Quality {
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

func historyBarAsOf(bar ibkrlib.HistoricalBar, fallback time.Time) time.Time {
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

func historyBarSessionDate(bar ibkrlib.HistoricalBar) string {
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

func gammaOperationalCadence(env *rpc.GammaZeroSPXResult, now time.Time) string {
	if env == nil || env.Result == nil || env.Result.AsOf.IsZero() {
		return rpc.DataCadenceNoLastGood
	}
	completedDate, current, ok := lastCompletedOptionsSession(now)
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

func gammaPublicationPending(env *rpc.GammaZeroSPXResult, now time.Time) bool {
	if env == nil || env.Result == nil || env.Result.AsOf.IsZero() || !env.Refreshing {
		return false
	}
	completedDate, current, ok := lastCompletedOptionsSession(now)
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
	return !now.Before(current.Open) && now.Before(current.Open.Add(gammaPublicationWindow))
}

func lastCompletedOptionsSession(now time.Time) (string, marketcal.Session, bool) {
	return lastCompletedMarketSession(now, marketcal.MarketUSOptions)
}

func lastCompletedMarketSession(now time.Time, market marketcal.Market) (string, marketcal.Session, bool) {
	completed, current, ok := lastCompletedMarketSessionWindow(now, market)
	return completed.Date, current, ok
}

func lastCompletedMarketSessionWindow(now time.Time, market marketcal.Market) (marketcal.Session, marketcal.Session, bool) {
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

func loadMarketState(store *corestore.Store, scopeKey, kind string) ([]byte, bool, error) {
	if store == nil {
		return nil, false, errors.New("market observation authority is not attached")
	}
	doc, ok, err := store.GetStateDocument(context.Background(), scopeKey, kind)
	if err != nil || !ok {
		return nil, ok, err
	}
	return append([]byte(nil), doc.JSON...), true, nil
}

func saveMarketState(store *corestore.Store, scopeKey, stateKind string, input corestore.ObservationInput) error {
	return saveMarketStateContext(context.Background(), store, scopeKey, stateKind, input)
}

func saveMarketStateContext(ctx context.Context, store *corestore.Store, scopeKey, stateKind string, input corestore.ObservationInput) error {
	if store == nil {
		return errors.New("market observation authority is not attached")
	}
	return saveMarketDocument(ctx, store, scopeKey, stateKind, input.Payload)
}

func saveMarketDocument(ctx context.Context, store *corestore.Store, scopeKey, stateKind string, payload []byte) error {
	if store == nil {
		return errors.New("market observation authority is not attached")
	}
	digest := sha256.Sum256(payload)
	for range marketAuthorityWriteAttempts {
		revision, stored, ok, err := store.StateDocumentDigest(ctx, scopeKey, stateKind)
		if err != nil {
			return err
		}
		if ok && stored == digest {
			return nil
		}
		_, err = store.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
			ScopeKey:         scopeKey,
			Kind:             stateKind,
			ExpectedRevision: revision,
			JSON:             payload,
		})
		if !errors.Is(err, corestore.ErrRevisionConflict) {
			return err
		}
	}
	return fmt.Errorf("save market document %s/%s: %w after %d attempts", scopeKey, stateKind, corestore.ErrRevisionConflict, marketAuthorityWriteAttempts)
}

func validateRegimeSnapshotPublication(publication regimeSnapshotPublication) error {
	if publication.Revision <= 0 || publication.PublishedAt.IsZero() || publication.Fingerprint.Key == "" || publication.Fingerprint.Version == "" {
		return errors.New("regime snapshot publication identity is incomplete")
	}
	return nil
}

func hasAnyRegimeSnapshotPublicationIdentity(publication regimeSnapshotPublication) bool {
	return publication.Revision != 0 || !publication.PublishedAt.IsZero() ||
		publication.Fingerprint.Version != "" || publication.Fingerprint.Key != ""
}
