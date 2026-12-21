// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"net/http"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// Exported constants and sentinel errors for daemon integration.
const (
	GammaInput                = regimeGammaInput
	HistoryStateKind          = regimeHistoryStateKind
	SeriesStateKind           = regimeSeriesStateKind
	SnapshotStateKind         = regimeSnapshotStateKind
	FreshnessDailyClose       = regimeFreshnessDailyClose
	SeriesRefreshCadence      = regimeSeriesRefreshCadence
	VIX3MCrossSourceTolerance = vix3mCrossSourceTolerance
)

var (
	ErrSnapshotRefreshIncomplete = errRegimeSnapshotRefreshIncomplete
	StreakIndicators             = streakIndicators
	TreasuryHTTPClient           = &regimeTreasuryHTTPClient
)

// Exported types for daemon integration.
type (
	Gaps                     = regimeGaps
	HistoryCache             = regimeHistoryCache
	SeriesCache              = regimeSeriesCache
	SeriesPoint              = regimeSeriesPoint
	SnapshotCache            = regimeSnapshotCache
	SnapshotCacheOptions     = regimeSnapshotCacheOptions
	SnapshotCacheView        = regimeSnapshotCacheView
	SnapshotPublication      = regimeSnapshotPublication
	SnapshotRefreshFunc      = regimeSnapshotRefreshFunc
	SnapshotAfterPublishFunc = regimeSnapshotAfterPublishFunc
	SnapshotCacheUnavailable = regimeSnapshotCacheUnavailableError
	SnapshotStateStore       = regimeSnapshotStateStore
	PublicationPending       = regimePublicationPending
	PublicSourceStatusError  = publicSourceStatusError
	HYGSPYStreaks            = hygSpyStreaks
	StreakIndicator          = streakIndicator
)

// Exported helpers & functions.
func Plural(n int, one, many string) string { return plural(n, one, many) }

func BrokerDisplayName(kind broker.Kind) string { return brokerDisplayName(kind) }

func GapWarnings(kind broker.Kind, gaps *Gaps) []rpc.RegimeWarning {
	return regimeGapWarnings(kind, gaps)
}

func (g *regimeGaps) Add(symbol string, refusal error) { g.add(symbol, refusal) }
func (g *regimeGaps) List() []string                   { return g.list() }
func (g *regimeGaps) Refusal(sym string) error         { return g.refusal(sym) }

func AnnotateMetadata(r *rpc.RegimeSnapshotResult, policies map[string]RowPolicy) {
	annotateRegimeMetadata(r, policies)
}

func BuildComposite(r *rpc.RegimeSnapshotResult) rpc.RegimeComposite { return buildRegimeComposite(r) }
func BuildSummary(r *rpc.RegimeSnapshotResult) rpc.RegimeSummary     { return buildRegimeSummary(r) }
func BuildWarnings(r *rpc.RegimeSnapshotResult) []rpc.RegimeWarning  { return buildRegimeWarnings(r) }
func ClusterScheduled(r rpc.RegimeSnapshotResult, cluster string) bool {
	return regimeClusterScheduled(r, cluster)
}

func BandForVIX(r rpc.RegimeVIXTerm) string                 { return bandForVIX(r) }
func BandForVolOfVol(r rpc.RegimeVolOfVol) string           { return bandForVolOfVol(r) }
func BandForHYGSPY(r rpc.RegimeHYGSPYDivergence) string     { return bandForHYGSPY(r) }
func BandForCreditSpreads(r rpc.RegimeCreditSpreads) string { return bandForCreditSpreads(r) }
func BandForFundingStress(r rpc.RegimeFundingStress) string { return bandForFundingStress(r) }
func BandForUSDJPY(r rpc.RegimeUSDJPY) string               { return bandForUSDJPY(r) }
func BandForGamma(r rpc.RegimeGammaZero) string             { return bandForGamma(r) }
func BandForBreadth(r rpc.RegimeBreadth) string             { return bandForBreadth(r) }

func ClassifyFundingStressBand(spreadBps, rise5Bps *float64) string {
	return classifyFundingStressBand(spreadBps, rise5Bps)
}
func ClassifyVolOfVolBand(vvix, rise5d *float64) string {
	return classifyVolOfVolBand(vvix, rise5d)
}

func GatewayAsOf(now time.Time, status, dataType, source string, qs ...*rpc.Quality) *rpc.RegimeAsOfSummary {
	return gatewayAsOf(now, status, dataType, source, qs...)
}
func HYGSPYRowAsOf(now time.Time, r rpc.RegimeHYGSPYDivergence) *rpc.RegimeAsOfSummary {
	return hygSPYRowAsOf(now, r)
}
func HistoryCurrent(bars []ibkrlib.HistoricalBar, now time.Time) bool {
	return regimeHistoryCurrent(bars, now)
}
func HistoryMinBars(days int) int { return regimeHistoryMinBars(days) }

func Range52WFromBars(bars []ibkrlib.HistoricalBar, last float64, now time.Time) *rpc.RegimeRange52W {
	return range52WFromBars(bars, last, now)
}
func Range52WFromSeries(points []SeriesPoint, last float64, now time.Time) *rpc.RegimeRange52W {
	return range52WFromSeries(points, last, now)
}

func BreadthCadenceClass(res *rpc.RegimeSnapshotResult, now time.Time) string {
	return breadthCadenceClass(res, now)
}
func GammaCadenceClass(res *rpc.RegimeSnapshotResult, now time.Time) string {
	return gammaCadenceClass(res, now)
}
func USDJPYCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return usdJpyCadenceClass(res, nowNY)
}
func VIXTermCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return vixTermCadenceClass(res, nowNY)
}
func VolOfVolCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return volOfVolCadenceClass(res, nowNY)
}
func VolOfVolNextDue(res *rpc.RegimeSnapshotResult, nowNY time.Time) *time.Time {
	return volOfVolNextDue(res, nowNY)
}
func VIX3MDisseminating(nowNY time.Time) bool { return vix3mDisseminating(nowNY) }
func VIX3MLastDisseminationWindow(now time.Time) (time.Time, time.Time, bool) {
	return vix3mLastDisseminationWindow(now)
}
func VIX3MCarryWithinTolerance(row rpc.RegimeVIXTerm, nowNY time.Time) bool {
	return vix3mCarryWithinTolerance(row, nowNY)
}
func VIX3MTickQuality(observedAt, now time.Time, dataType string) *rpc.Quality {
	return vix3mTickQuality(observedAt, now, dataType)
}
func VIXTermPublicationPending(res *rpc.RegimeSnapshotResult, nowNY time.Time) (PublicationPending, bool) {
	return vixTermPublicationPending(res, nowNY)
}
func VolOfVolPublicationPending(res *rpc.RegimeSnapshotResult, nowNY time.Time) (PublicationPending, bool) {
	return volOfVolPublicationPending(res, nowNY)
}
func (p regimePublicationPending) Receiving() string { return p.receiving() }

func NYDateNow() time.Time                       { return nyDateNow() }
func NYTime(t time.Time) time.Time               { return nyTime(t) }
func USEquityRTHOpen(now time.Time) bool         { return usEquityRTHOpen(now) }
func NYTradingSessionKey(nowNY time.Time) string { return nyTradingSessionKey(nowNY) }

func FetchCBOEVIX3MSeries(ctx context.Context) ([]SeriesPoint, error) {
	return fetchCBOEVIX3MSeries(ctx)
}
func FetchCBOEVVIXSeries(ctx context.Context) ([]SeriesPoint, error) {
	return fetchCBOEVVIXSeries(ctx)
}
func FetchOfficialRegimeSeries(ctx context.Context, seriesID string) ([]SeriesPoint, error) {
	return fetchOfficialRegimeSeries(ctx, seriesID)
}
func FetchCSVSeries(ctx context.Context, endpoint, valueColumn, dateLayout string) ([]SeriesPoint, error) {
	return fetchCSVSeries(ctx, endpoint, valueColumn, dateLayout)
}
func FetchTreasury13WeekBill(ctx context.Context) ([]SeriesPoint, error) {
	return fetchTreasury13WeekBill(ctx)
}
func TreasuryBillMonths(now time.Time) [2]string  { return treasuryBillMonths(now) }
func TreasuryBillRatesXMLURL(month string) string { return treasuryBillRatesXMLURL(month) }
func SetTreasuryHTTPClientForTest(c *http.Client) *http.Client {
	prev := regimeTreasuryHTTPClient
	regimeTreasuryHTTPClient = c
	return prev
}
func LatestSeriesPoint(points []SeriesPoint) (SeriesPoint, bool) { return latestSeriesPoint(points) }
func LaggedSeriesPoint(points []SeriesPoint, observationsBack int) (SeriesPoint, bool) {
	return laggedSeriesPoint(points, observationsBack)
}
func LatestSeriesPointAtOrBefore(points []SeriesPoint, day time.Time, slackDays int) (SeriesPoint, bool) {
	return latestSeriesPointAtOrBefore(points, day, slackDays)
}
func SeriesObservationAge(date, now time.Time) time.Duration { return seriesObservationAge(date, now) }

func SeriesPublisher(seriesID string) string { return regimeSeriesPublisher(seriesID) }
func SeriesSourceFailure(err error, at time.Time) rpc.SourceFailure {
	return regimeSeriesSourceFailure(err, at)
}

// HistoryCache exported constructors & methods.
func NewHistoryCache(dir string, logWarnf func(format string, args ...any)) *HistoryCache {
	return newRegimeHistoryCache(dir, logWarnf)
}
func HistoryCacheDefaultDir() (string, error) { return regimeHistoryCacheDefaultDir() }
func (c *regimeHistoryCache) Fetch(ctx context.Context, sym string, days int, fetcher func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error)) ([]ibkrlib.HistoricalBar, error) {
	return c.fetch(ctx, sym, days, fetcher)
}
func (c *regimeHistoryCache) CachedUsable(sym string, days int, now time.Time, requireFreshFetch bool) ([]ibkrlib.HistoricalBar, bool) {
	return c.cachedUsable(sym, days, now, requireFreshFetch)
}
func (c *regimeHistoryCache) Put(sym string, days int, bars []ibkrlib.HistoricalBar, fetchedAt time.Time) {
	c.put(sym, days, bars, fetchedAt)
}
func (c *regimeHistoryCache) Get(sym string, days int) (regimeHistoryCacheEntry, bool) {
	return c.get(sym, days)
}

// SeriesCache exported constructors & methods.
func NewSeriesCache(dir string, warnf func(format string, args ...any)) *SeriesCache {
	return newRegimeSeriesCache(dir, warnf)
}
func SeriesCacheDefaultDir() (string, error) { return regimeSeriesCacheDefaultDir() }
func (c *regimeSeriesCache) Fetch(ctx context.Context, seriesID string, fetcher func(context.Context, string) ([]SeriesPoint, error)) ([]SeriesPoint, error) {
	return c.fetch(ctx, seriesID, fetcher)
}
func (c *regimeSeriesCache) ApplyRefusal(row *rpc.DataSourceHealth, now time.Time, seriesIDs ...string) {
	c.applyRefusal(row, now, seriesIDs...)
}
func (c *regimeSeriesCache) SetNowForTest(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

// SnapshotCache exported constructors & methods.
func LoadSnapshotCache(ctx context.Context, daemonCtx context.Context, store SnapshotStateStore, opts SnapshotCacheOptions) (*SnapshotCache, error) {
	return loadRegimeSnapshotCache(ctx, daemonCtx, store, opts)
}
func EncodeSnapshotDocument(snapshot *rpc.RegimeSnapshotResult) ([]byte, rpc.Fingerprint, error) {
	return encodeRegimeSnapshotDocument(snapshot)
}
func DecodeSnapshotDocument(raw []byte) (*rpc.RegimeSnapshotResult, error) {
	return decodeRegimeSnapshotDocument(raw)
}
func MaterializeSnapshotCacheView(view SnapshotCacheView, raw []byte) (SnapshotCacheView, error) {
	return materializeRegimeSnapshotCacheView(view, raw)
}
func (cache *regimeSnapshotCache) Serve(ctx context.Context, refresh SnapshotRefreshFunc) (SnapshotCacheView, error) {
	return cache.serve(ctx, refresh)
}
func (cache *regimeSnapshotCache) Current() (SnapshotCacheView, error) {
	return cache.current()
}
func (cache *regimeSnapshotCache) Held() (int64, bool) { return cache.held() }
func (cache *regimeSnapshotCache) Refreshing() bool    { return cache.refreshing() }
func (cache *regimeSnapshotCache) Wait()               { cache.wait() }
func (cache *regimeSnapshotCache) AllowRefreshNow()    { cache.allowRefreshNow() }
func (cache *regimeSnapshotCache) InvalidateForDependencyPublication() bool {
	return cache.invalidateForDependencyPublication()
}
func (cache *regimeSnapshotCache) StartRefreshAhead(refresh SnapshotRefreshFunc, ahead time.Duration) bool {
	return cache.startRefreshAhead(refresh, ahead)
}
func (cache *regimeSnapshotCache) ProjectionFailure() (bool, int64) {
	return cache.projectionFailure()
}
func (cache *regimeSnapshotCache) MarkProjectionRepaired(revision int64) error {
	return cache.markProjectionRepaired(revision)
}
func (cache *regimeSnapshotCache) ClearFailureBackoff() { cache.clearFailureBackoff() }
func (cache *regimeSnapshotCache) SetFailureCodeForTest(code rpc.RegimeAuthorityFailureCode) {
	cache.mu.Lock()
	cache.failureCode = code
	cache.mu.Unlock()
}
func (cache *regimeSnapshotCache) SetLastSuccessAtForTest(at time.Time) {
	cache.mu.Lock()
	cache.lastSuccessAt = at
	cache.mu.Unlock()
}

// StreakStore extra exported helpers used by daemon projection/recovery.
func (s *StreakStore) SavePublicationContext(ctx context.Context, publication SnapshotPublication) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLockedContextPublication(ctx, publication)
}

func (s *StreakStore) EntryCountForTest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// IndicatorHandle exposes read/attach operations on a streakIndicator outside regimecore.
type IndicatorHandle struct {
	ind streakIndicator
}

func (h IndicatorHandle) Key() string { return h.ind.key() }
func (h IndicatorHandle) BandAndValue(res *rpc.RegimeSnapshotResult) (string, float64) {
	return h.ind.bandAndValue(res)
}
func (h IndicatorHandle) DisplayBand(res *rpc.RegimeSnapshotResult) string {
	return h.ind.displayBand(res)
}
func (h IndicatorHandle) ExitHoldsRed(res *rpc.RegimeSnapshotResult) bool {
	return h.ind.exitHoldsRed(res)
}
func (h IndicatorHandle) Fresh(res *rpc.RegimeSnapshotResult, now time.Time) bool {
	return h.ind.fresh(res, now)
}
func (h IndicatorHandle) AttachStreak(res *rpc.RegimeSnapshotResult, s *rpc.StreakInfo) {
	h.ind.attachStreak(res, s)
}
func (h IndicatorHandle) Depth(res *rpc.RegimeSnapshotResult) *float64 {
	return h.ind.depth(res)
}

// Indicators returns all registered streak indicators via exported handles.
func Indicators() []IndicatorHandle {
	out := make([]IndicatorHandle, len(streakIndicators))
	for i, ind := range streakIndicators {
		out[i] = IndicatorHandle{ind: ind}
	}
	return out
}

// NewSnapshotCacheUnavailableError constructs a wrapped SnapshotCacheUnavailable error.
func NewSnapshotCacheUnavailableError(cause error) error {
	return &regimeSnapshotCacheUnavailableError{cause: cause}
}

// SetOpenD configures OpenD provenance labeling on HistoryCache.
func (c *regimeHistoryCache) SetOpenD(v bool) {
	c.mu.Lock()
	c.opend = v
	c.mu.Unlock()
}

// Test helpers for daemon tests exercising SeriesCache and SnapshotCache.
func NewPublicSourceStatusError(endpoint, status string) error {
	return &publicSourceStatusError{endpoint: endpoint, status: status}
}

func (c *regimeSeriesCache) PutForTest(seriesID string, points []SeriesPoint, fetchedAt time.Time) []SeriesPoint {
	return c.put(seriesID, points, fetchedAt)
}

func (c *regimeSeriesCache) NoteFailureForTest(seriesID string, err error, now time.Time) bool {
	return c.noteFailure(seriesID, err, now)
}

func (c *regimeSeriesCache) BackingOffForTest(seriesID string, now time.Time) (time.Time, bool) {
	f, ok := c.backingOff(seriesID, now)
	return f.NextAttempt, ok
}

func (c *regimeSeriesCache) HasEntryForTest(seriesID string) bool {
	_, ok := c.get(seriesID)
	return ok
}

func (c *regimeSeriesCache) EntryRefusalForTest(seriesID string) (*time.Time, int, bool) {
	e, ok := c.get(seriesID)
	if !ok || e.Refusal == nil {
		return nil, 0, false
	}
	return &e.Refusal.NextAttempt, e.Refusal.Attempts, true
}

// SnapshotCacheTestConfig seeds an in-memory SnapshotCache for daemon unit tests.
type SnapshotCacheTestConfig struct {
	Raw           []byte
	Fingerprint   rpc.Fingerprint
	Revision      int64
	LastSuccessAt time.Time
	FreshFor      time.Duration
	Now           func() time.Time
	FailureCode   rpc.RegimeAuthorityFailureCode
}

func NewSnapshotCacheForTest(cfg SnapshotCacheTestConfig) *SnapshotCache {
	return &regimeSnapshotCache{
		raw:           cfg.Raw,
		fingerprint:   cfg.Fingerprint,
		revision:      cfg.Revision,
		lastSuccessAt: cfg.LastSuccessAt,
		freshFor:      cfg.FreshFor,
		now:           cfg.Now,
		failureCode:   cfg.FailureCode,
	}
}

func (cache *regimeSnapshotCache) ViewStateForTest() (SnapshotCacheView, []byte) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now
	if cache.now != nil {
		now = cache.now
	}
	return cache.viewStateLocked(now())
}

func (cache *regimeSnapshotCache) FingerprintForTest() rpc.Fingerprint {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.fingerprint
}

func (h HYGSPYStreaks) BandAndValue(res *rpc.RegimeSnapshotResult) (string, float64) {
	return h.bandAndValue(res)
}

func (h HYGSPYStreaks) Fresh(res *rpc.RegimeSnapshotResult, now time.Time) bool {
	return h.fresh(res, now)
}

func (c *regimeHistoryCache) WarnFallbackForTest(sym string, days int, live []ibkrlib.HistoricalBar, err error) {
	c.warnFallback(sym, days, live, err)
}

func SetTreasuryBillRatesXMLURLForTest(fn func(string) string) func(string) string {
	prev := treasuryBillRatesXMLURL
	treasuryBillRatesXMLURL = fn
	return prev
}

func (s *StreakStore) SeedEntriesAndSavePublicationForTest(ctx context.Context, entries map[string]StreakEntry, publication SnapshotPublication) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entries != nil {
		s.entries = cloneStreakEntries(entries)
	}
	s.loaded = true
	return s.saveLockedContextPublication(ctx, publication)
}

func (s *StreakStore) EntryForTest(key string) (StreakEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	return e, ok
}
