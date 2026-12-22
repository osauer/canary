// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/earnings"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	regimeSeriesCacheFreshFor       = 12 * time.Hour
	regimeSeriesCacheMaxFallbackAge = 14 * 24 * time.Hour
	SeriesStateKind                 = "regime_official_series.current.v1"
	regimeSeriesObservationKind     = "regime_official_series.snapshot.v1"
	// regimeSeriesMaxObservationLag is how far the newest observation in a
	// freshly fetched series may trail the fetch time before the write is
	// flagged. Every cached official series publishes each business day;
	// six calendar days absorbs a long weekend, a holiday, and a one-day
	// publication lag, and sits below the seven-day stale threshold so the
	// log attributes the shortfall to the upstream before the dashboard
	// lamp can go stale from it. A truncated-but-parsable response is
	// indistinguishable from real publication lag at this boundary; the
	// flag names the expectation so either cause surfaces the moment it is
	// written, not a session later.
	regimeSeriesMaxObservationLag = 6 * 24 * time.Hour
	// SeriesRefreshCadence is how long a series may go without an
	// answer from its publisher before the refusal is a source concern. The
	// cache re-reads every 12 hours and each series publishes once a business
	// day, so a day without an answer is two missed reads.
	SeriesRefreshCadence = 24 * time.Hour
)

// SeriesCache keeps official daily public-rate series from flapping on
// routine regime reads. OAS/funding rows are slow-changing daily data; a
// recently fetched local copy is preferable to marking the indicator missing
// because one HTTP request timed out.
type SeriesCache struct {
	mu             sync.Mutex
	dir            string // sealed legacy cache; never used after UseCoreStore
	authority      *corestore.Store
	mem            map[string]regimeSeriesCacheEntry
	freshFor       time.Duration
	maxFallbackAge time.Duration
	warnf          func(format string, args ...any)
	now            func() time.Time
	// failures remembers the open fetch failure per series. The publisher is
	// asked again only when its backoff lapses, not on every regime read
	// (about every four minutes: FRED was once asked 30 times an hour while
	// it refused, Treasury 300 times in two days), and the
	// log warns when a failure opens or its text changes and bookends the
	// recovery with the attempt count.
	failures map[string]regimeSeriesFailure
}

type regimeSeriesFailure struct {
	// text is the latest failure as logged; empty for a refusal restored
	// from the store, whose text was never kept.
	text string
	regimeSeriesRefusal
}

// regimeSeriesRefusal is the open failure of one series: when it began, how
// often the publisher was asked since, when it is asked next, and the typed
// latest failure. It is stored with the retained series so a restart neither
// resets the backoff nor hides the refusal from data health.
type regimeSeriesRefusal struct {
	Since       time.Time         `json:"since"`
	Attempts    int               `json:"attempts"`
	NextAttempt time.Time         `json:"next_attempt"`
	Failure     rpc.SourceFailure `json:"failure"`
}

type regimeSeriesCacheEntry struct {
	SeriesID  string               `json:"series_id"`
	FetchedAt time.Time            `json:"fetched_at"`
	Points    []SeriesPoint        `json:"points"`
	Refusal   *regimeSeriesRefusal `json:"refusal,omitempty"`
}

// SeriesCache exported constructors & methods.
func NewSeriesCache(dir string, warnf func(format string, args ...any)) *SeriesCache {
	return &SeriesCache{
		dir:            dir,
		mem:            map[string]regimeSeriesCacheEntry{},
		freshFor:       regimeSeriesCacheFreshFor,
		maxFallbackAge: regimeSeriesCacheMaxFallbackAge,
		warnf:          warnf,
		now:            time.Now,
		failures:       map[string]regimeSeriesFailure{},
	}
}

func (c *SeriesCache) warn(format string, args ...any) {
	if c.warnf != nil {
		c.warnf(format, args...)
	}
}

// NoteFailure records a failed fetch, schedules the next one on the shared
// Refusal backoff, and reports whether it repeats the failure already open
// for the series (same error text).
func (c *SeriesCache) NoteFailure(seriesID string, err error, now time.Time) (repeat bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failures == nil {
		c.failures = map[string]regimeSeriesFailure{}
	}
	text := err.Error()
	f, open := c.openFailureLocked(seriesID)
	if !open {
		f.Since = now
	}
	repeat = open && f.text == text
	var previousWait time.Duration
	if open {
		previousWait = f.NextAttempt.Sub(f.Failure.FailedAt)
	}
	f.text = text
	f.Attempts++
	f.Failure = SeriesSourceFailure(err, now)
	f.NextAttempt = now.Add(earnings.SourceRefusalBackoff(previousWait))
	c.failures[seriesID] = f
	if entry, ok := c.entryLocked(seriesID); ok {
		refusal := f.regimeSeriesRefusal
		entry.Refusal = &refusal
		c.mem[seriesID] = entry
		_ = c.saveLocked(entry)
	}
	return repeat
}

// openFailureLocked returns the open failure of a series: the one this
// process saw, else the one stored with the retained series before a restart.
func (c *SeriesCache) openFailureLocked(seriesID string) (regimeSeriesFailure, bool) {
	if f, ok := c.failures[seriesID]; ok {
		return f, true
	}
	if entry, ok := c.entryLocked(seriesID); ok && entry.Refusal != nil {
		return regimeSeriesFailure{regimeSeriesRefusal: *entry.Refusal}, true
	}
	return regimeSeriesFailure{}, false
}

// entryLocked returns the retained series, reading the store on first use.
// The caller owns the lock and must not mutate the returned points.
func (c *SeriesCache) entryLocked(seriesID string) (regimeSeriesCacheEntry, bool) {
	if entry, ok := c.mem[seriesID]; ok {
		return entry, true
	}
	entry, err := c.loadLocked(seriesID)
	if err != nil {
		return regimeSeriesCacheEntry{}, false
	}
	c.mem[seriesID] = entry
	return entry, true
}

// backingOff reports the open failure of a series whose next attempt is not
// yet due.
func (c *SeriesCache) backingOff(seriesID string, now time.Time) (regimeSeriesFailure, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, open := c.openFailureLocked(seriesID)
	return f, open && now.Before(f.NextAttempt)
}

// clearFailure closes the open failure for a series on a successful fetch.
// Put drops the stored copy with the entry it replaces.
func (c *SeriesCache) clearFailure(seriesID string) (attempts int, since time.Time, open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, open := c.openFailureLocked(seriesID)
	delete(c.failures, seriesID)
	return f.Attempts, f.Since, open
}

// SeriesSourceFailure types a fetch error on the shared source-failure
// vocabulary. A publisher's HTTP refusal and every transport failure may
// clear by themselves; an answer that does not parse needs a change.
func SeriesSourceFailure(err error, at time.Time) rpc.SourceFailure {
	f := rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStagePublicSourceRequest, FailedAt: at, Retryable: true}
	switch {
	case errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err):
		f.Code = rpc.SourceFailureTimeout
	case isDNSError(err):
		f.Code = rpc.SourceFailureDNSFailed
	case isPublicSourceStatus(err):
		f.Code = rpc.SourceFailureProtocolRejected
	case isTransportError(err):
	default:
		f.Code, f.Stage, f.Retryable = rpc.SourceFailureInvalidPayload, rpc.SourceFailureStagePublicSourceParse, false
	}
	return f
}

func isNetTimeout(err error) bool {
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

func isDNSError(err error) bool {
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

func isPublicSourceStatus(err error) bool {
	_, ok := errors.AsType[*PublicSourceStatusError](err)
	return ok
}

// isTransportError reports a request that never produced a response.
func isTransportError(err error) bool {
	_, ok := errors.AsType[*url.Error](err)
	return ok || errors.Is(err, context.Canceled)
}

// UseCoreStore makes daemon.db the only authority; the cache directory is no
// longer read.
func (c *SeriesCache) UseCoreStore(store *corestore.Store) error {
	if c == nil {
		return fmt.Errorf("regime series cache: nil store")
	}
	if store == nil {
		return fmt.Errorf("regime series cache: nil corestore")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authority = store
	c.mem = map[string]regimeSeriesCacheEntry{}
	return nil
}

// SeriesCacheDefaultDir is the legacy cache directory.
func SeriesCacheDefaultDir() (string, error) {
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return filepath.Join(v, "ibkr", "regime-series"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".cache", "ibkr", "regime-series"), nil
}

// Fetch returns the cached series while it is fresh, otherwise calls fetcher.
// After a failure, and until its retry is due, it serves a cached copy that is
// not too old, or an error.
func (c *SeriesCache) Fetch(ctx context.Context, seriesID string, fetcher func(context.Context, string) ([]SeriesPoint, error)) ([]SeriesPoint, error) {
	if c == nil {
		return fetcher(ctx, seriesID)
	}
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	if points, ok := c.cachedUsable(seriesID, now, true); ok {
		return points, nil
	}
	// A publisher that just refused is not asked again on every read: until
	// its backoff lapses the read is served as the refused attempt left it.
	if open, waiting := c.backingOff(seriesID, now); waiting {
		if points, ok := c.cachedUsable(seriesID, now, false); ok {
			return points, nil
		}
		return nil, fmt.Errorf("official series %s: last read failed (%s); next attempt %s", seriesID, open.Failure.Code, open.NextAttempt.UTC().Format(time.RFC3339))
	}
	points, err := fetcher(ctx, seriesID)
	if err == nil {
		if attempts, since, open := c.clearFailure(seriesID); open && attempts > 1 {
			c.warn("official series %s: fetch recovered after %d failed attempts since %s", seriesID, attempts, since.UTC().Format(time.RFC3339))
		}
		return c.Put(seriesID, points, now), nil
	}
	// A read the caller gave up on (a daemon stopping mid-fetch) says nothing
	// about the publisher: it opens no refusal and delays no later read.
	if errors.Is(ctx.Err(), context.Canceled) {
		if points, ok := c.cachedUsable(seriesID, now, false); ok {
			return points, nil
		}
		return nil, err
	}
	// The same failure on every attempt is one incident: warn when it opens
	// or its text changes, stay quiet while it repeats, and bookend the
	// recovery.
	repeat := c.NoteFailure(seriesID, err, now)
	if points, ok := c.cachedUsable(seriesID, now, false); ok {
		if !repeat {
			latest, _ := LatestSeriesPoint(points)
			c.warn("official series %s: fetch failed (%v); serving cached series ending %s (repeats of this failure stay quiet until it changes or recovers)", seriesID, err, latest.Date.Format("2006-01-02"))
		}
		return points, nil
	}
	if !repeat {
		c.warn("official series %s: fetch failed (%v); no usable cached fallback (repeats of this failure stay quiet until it changes or recovers)", seriesID, err)
	}
	return nil, err
}

func (c *SeriesCache) cachedUsable(seriesID string, now time.Time, requireFreshFetch bool) ([]SeriesPoint, bool) {
	entry, ok := c.get(seriesID)
	if !ok || len(entry.Points) == 0 {
		return nil, false
	}
	if requireFreshFetch && now.Sub(entry.FetchedAt) > c.freshFor {
		return nil, false
	}
	if !requireFreshFetch && latestAge(entry.Points, now) > c.maxFallbackAge {
		return nil, false
	}
	return cloneRegimeSeries(entry.Points), true
}

func (c *SeriesCache) get(seriesID string) (regimeSeriesCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entryLocked(seriesID)
	if !ok {
		return regimeSeriesCacheEntry{}, false
	}
	return cloneRegimeSeriesEntry(entry), true
}

// Put stores a freshly fetched series and returns the series the cache
// retained, which is what the caller must use for this read. A fetch whose
// newest observation is older than the stored entry's is refused: an upstream
// that silently serves truncated content must not replace a better copy and
// then be trusted for the full fresh window. The kept entry is re-stamped
// with the fetch time — upstream was just consulted and had nothing newer, so
// retrying before the fresh window lapses would only refetch the same
// regression.
func (c *SeriesCache) Put(seriesID string, points []SeriesPoint, fetchedAt time.Time) []SeriesPoint {
	if len(points) == 0 {
		return nil
	}
	candidate, _ := LatestSeriesPoint(points)
	c.mu.Lock()
	defer c.mu.Unlock()
	existing, ok := c.mem[seriesID]
	if !ok {
		if loaded, err := c.loadLocked(seriesID); err == nil {
			existing, ok = loaded, true
		}
	}
	if ok {
		if prev, has := LatestSeriesPoint(existing.Points); has && prev.Date.After(candidate.Date) {
			c.warn("official series %s: refusing fetched series ending %s; keeping cached series ending %s",
				seriesID, candidate.Date.Format("2006-01-02"), prev.Date.Format("2006-01-02"))
			existing.FetchedAt = fetchedAt
			existing.Refusal = nil
			c.mem[seriesID] = cloneRegimeSeriesEntry(existing)
			_ = c.saveLocked(existing)
			return cloneRegimeSeries(existing.Points)
		}
	}
	if lag := fetchedAt.Sub(candidate.Date); lag > regimeSeriesMaxObservationLag {
		c.warn("official series %s: fetched series ends %s, %.0f days behind a business-daily publication cadence; serving it, but the upstream is late or truncated",
			seriesID, candidate.Date.Format("2006-01-02"), lag.Hours()/24)
	}
	entry := regimeSeriesCacheEntry{
		SeriesID:  seriesID,
		FetchedAt: fetchedAt,
		Points:    cloneRegimeSeries(points),
	}
	c.mem[seriesID] = cloneRegimeSeriesEntry(entry)
	_ = c.saveLocked(entry)
	return cloneRegimeSeries(entry.Points)
}

func (c *SeriesCache) loadLocked(seriesID string) (regimeSeriesCacheEntry, error) {
	var data []byte
	if c.authority != nil {
		var ok bool
		var err error
		data, ok, err = stateio.LoadMarketState(c.authority, regimeSeriesAuthorityScope(seriesID), SeriesStateKind)
		if err != nil {
			return regimeSeriesCacheEntry{}, fmt.Errorf("read official series authority for %s: %w", seriesID, err)
		}
		if !ok {
			return regimeSeriesCacheEntry{}, os.ErrNotExist
		}
	} else {
		var err error
		data, err = os.ReadFile(c.path(seriesID))
		if err != nil {
			return regimeSeriesCacheEntry{}, err
		}
	}
	var entry regimeSeriesCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return regimeSeriesCacheEntry{}, err
	}
	if entry.SeriesID != seriesID || len(entry.Points) == 0 {
		return regimeSeriesCacheEntry{}, fmt.Errorf("regime series cache: bad entry for %s", seriesID)
	}
	return entry, nil
}

func (c *SeriesCache) saveLocked(entry regimeSeriesCacheEntry) error {
	if c.authority != nil {
		payload, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		latest, _ := LatestSeriesPoint(entry.Points)
		metadata, err := json.Marshal(struct {
			Version    int       `json:"version"`
			SeriesID   string    `json:"series_id"`
			FetchedAt  time.Time `json:"fetched_at"`
			LatestDate time.Time `json:"latest_date"`
			PointCount int       `json:"point_count"`
			Method     string    `json:"method"`
		}{
			Version: 1, SeriesID: entry.SeriesID, FetchedAt: entry.FetchedAt,
			LatestDate: latest.Date, PointCount: len(entry.Points), Method: "official published daily series",
		})
		if err != nil {
			return err
		}
		scope := regimeSeriesAuthorityScope(entry.SeriesID)
		return stateio.SaveMarketState(c.authority, scope, SeriesStateKind, corestore.ObservationInput{
			ScopeKey: scope, Source: regimeSeriesObservationSource(entry.SeriesID),
			Kind: regimeSeriesObservationKind, ObservedAt: entry.FetchedAt,
			ContentType: "application/json", Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
		})
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	path := c.path(entry.SeriesID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func regimeSeriesAuthorityScope(seriesID string) string {
	return "market/regime/official-series/" + strings.TrimSpace(seriesID)
}

func regimeSeriesObservationSource(seriesID string) string {
	switch seriesID {
	case FREDSeriesCP3M:
		return "federal_reserve"
	case FREDSeriesTBill3M:
		return "us_treasury"
	case "CBOE_VVIX", "CBOE_VIX3M":
		return "cboe"
	default:
		return "fred"
	}
}

func (c *SeriesCache) path(seriesID string) string {
	return filepath.Join(c.dir, sanitizeRegimeSeriesID(seriesID)+".json")
}

func sanitizeRegimeSeriesID(seriesID string) string {
	var b strings.Builder
	for _, r := range seriesID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "series"
	}
	return b.String()
}

func latestAge(points []SeriesPoint, now time.Time) time.Duration {
	latest, ok := LatestSeriesPoint(points)
	if !ok || latest.Date.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return now.Sub(latest.Date)
}

func cloneRegimeSeriesEntry(entry regimeSeriesCacheEntry) regimeSeriesCacheEntry {
	entry.Points = cloneRegimeSeries(entry.Points)
	return entry
}

func cloneRegimeSeries(points []SeriesPoint) []SeriesPoint {
	if len(points) == 0 {
		return nil
	}
	return slices.Clone(points)
}

// SeriesPublisher names who publishes a series, as a reader knows it.
func SeriesPublisher(seriesID string) string {
	switch regimeSeriesObservationSource(seriesID) {
	case "federal_reserve":
		return "the Federal Reserve"
	case "us_treasury":
		return "the U.S. Treasury"
	case "cboe":
		return "Cboe"
	default:
		return "FRED"
	}
}

// ApplyRefusal puts an open publisher refusal on the data-health row of the
// indicator the series feed, the way the earnings-date row reports Nasdaq's:
// inside the refresh cadence the served values are current and the row only
// names the refusal; past it the row is a source concern. A row that is
// already limited or unavailable keeps its state and gains the facts.
//
// When several series feed the row, the most severe open refusal speaks for
// it, so one series' concern is never hidden behind a sibling's milder
// refusal: a series without an answer inside the cadence (or never answered:
// fail-closed, it counts as past the cadence) beats one answered inside it;
// then a rejection that needs a change to clear beats a retryable one; then
// the refusal open longest. A series without an open refusal adds nothing.
func (c *SeriesCache) ApplyRefusal(row *rpc.DataSourceHealth, now time.Time, seriesIDs ...string) {
	if c == nil {
		return
	}
	pastCadence := func(lastAnswer time.Time) bool {
		return lastAnswer.IsZero() || now.Sub(lastAnswer) > SeriesRefreshCadence
	}
	moreSevere := func(f regimeSeriesRefusal, lastAnswer time.Time, than regimeSeriesRefusal, thanAnswer time.Time) bool {
		if a, b := pastCadence(lastAnswer), pastCadence(thanAnswer); a != b {
			return a
		}
		if a, b := !f.Failure.Retryable, !than.Failure.Retryable; a != b {
			return a
		}
		return f.Since.Before(than.Since)
	}
	c.mu.Lock()
	var refused regimeSeriesRefusal
	var publisher string
	var lastAnswer time.Time
	for _, id := range seriesIDs {
		f, open := c.openFailureLocked(id)
		if !open {
			continue
		}
		var answered time.Time
		if entry, ok := c.entryLocked(id); ok {
			answered = entry.FetchedAt
		}
		if publisher != "" && !moreSevere(f.regimeSeriesRefusal, answered, refused, lastAnswer) {
			continue
		}
		refused, publisher, lastAnswer = f.regimeSeriesRefusal, SeriesPublisher(id), answered
	}
	c.mu.Unlock()
	if publisher == "" {
		return
	}
	row.NextAttempt = refused.NextAttempt
	since := "No answer from " + publisher + " yet"
	if !lastAnswer.IsZero() {
		since = "No answer from " + publisher + " since " + lastAnswer.UTC().Format(time.RFC3339)
		row.ReceivedAt = lastAnswer
	}
	row.Detail = since + "; Canary asks less often while it refuses"
	// The row keeps what it says about the values' age; the refusal is added.
	served := row.Receiving
	if served == "" {
		served = "Prior values"
	}
	if !pastCadence(lastAnswer) {
		if row.State == "current" {
			row.Receiving = served + " · latest refresh failed"
		}
		return
	}
	if row.State == "current" {
		row.State, row.Receiving = "limited", served+" · refresh failing"
		row.ProblemIDs = []string{row.ID}
	}
	failure := refused.Failure
	row.Failure = &failure
	row.Action = "Canary retries automatically"
	if !failure.Retryable {
		row.Action = "Canary keeps retrying, but this rejection needs a publisher or Canary change to clear"
	}
}
