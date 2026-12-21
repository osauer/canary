// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	StreakKeyVIXTerm           = regimecore.StreakKeyVIXTerm
	StreakKeyVolOfVol          = regimecore.StreakKeyVolOfVol
	StreakKeyHYGSPY            = regimecore.StreakKeyHYGSPY
	StreakKeyCredit            = regimecore.StreakKeyCredit
	StreakKeyFunding           = regimecore.StreakKeyFunding
	StreakKeyUSDJPY            = regimecore.StreakKeyUSDJPY
	StreakKeyGammaZero         = regimecore.StreakKeyGammaZero
	StreakKeyBreadth           = regimecore.StreakKeyBreadth
	regimeGammaInput           = regimecore.GammaInput
	regimeHistoryStateKind     = regimecore.HistoryStateKind
	regimeSeriesStateKind      = regimecore.SeriesStateKind
	regimeSnapshotStateKind    = regimecore.SnapshotStateKind
	regimeFreshnessDailyClose  = regimecore.FreshnessDailyClose
	regimeSeriesRefreshCadence = regimecore.SeriesRefreshCadence
	vix3mCrossSourceTolerance  = regimecore.VIX3MCrossSourceTolerance
)

var (
	errRegimeSnapshotRefreshIncomplete = regimecore.ErrSnapshotRefreshIncomplete
	streakIndicators                   = regimecore.StreakIndicators
)

type (
	StreakStore                         = regimecore.StreakStore
	StreakEntry                         = regimecore.StreakEntry
	StreakInfo                          = regimecore.StreakInfo
	regimeRowPolicy                     = regimecore.RowPolicy
	regimeGaps                          = regimecore.Gaps
	regimeHistoryCache                  = regimecore.HistoryCache
	regimeSeriesCache                   = regimecore.SeriesCache
	regimeSeriesPoint                   = regimecore.SeriesPoint
	regimeSnapshotCache                 = regimecore.SnapshotCache
	regimeSnapshotCacheOptions          = regimecore.SnapshotCacheOptions
	regimeSnapshotCacheView             = regimecore.SnapshotCacheView
	regimeSnapshotPublication           = regimecore.SnapshotPublication
	regimeSnapshotRefreshFunc           = regimecore.SnapshotRefreshFunc
	regimeSnapshotAfterPublishFunc      = regimecore.SnapshotAfterPublishFunc
	regimeSnapshotCacheUnavailableError = regimecore.SnapshotCacheUnavailable
	regimePublicationPending            = regimecore.PublicationPending
	publicSourceStatusError             = regimecore.PublicSourceStatusError
	hygSpyStreaks                       = regimecore.HYGSPYStreaks
)

func NewStreakStore(dir string) *StreakStore    { return regimecore.NewStreakStore(dir) }
func DefaultStreakStoreDir() (string, error)    { return regimecore.DefaultStreakStoreDir() }
func plural(n int, one, many string) string     { return regimecore.Plural(n, one, many) }
func brokerDisplayName(kind broker.Kind) string { return regimecore.BrokerDisplayName(kind) }
func regimeGapWarnings(kind broker.Kind, gaps *regimeGaps) []rpc.RegimeWarning {
	return regimecore.GapWarnings(kind, gaps)
}
func annotateRegimeMetadata(r *rpc.RegimeSnapshotResult, policies map[string]regimeRowPolicy) {
	regimecore.AnnotateMetadata(r, policies)
}
func buildRegimeComposite(r *rpc.RegimeSnapshotResult) rpc.RegimeComposite {
	return regimecore.BuildComposite(r)
}
func buildRegimeSummary(r *rpc.RegimeSnapshotResult) rpc.RegimeSummary {
	return regimecore.BuildSummary(r)
}
func buildRegimeWarnings(r *rpc.RegimeSnapshotResult) []rpc.RegimeWarning {
	return regimecore.BuildWarnings(r)
}
func regimeClusterScheduled(r rpc.RegimeSnapshotResult, cluster string) bool {
	return regimecore.ClusterScheduled(r, cluster)
}
func bandForVIX(r rpc.RegimeVIXTerm) string             { return regimecore.BandForVIX(r) }
func bandForVolOfVol(r rpc.RegimeVolOfVol) string       { return regimecore.BandForVolOfVol(r) }
func bandForHYGSPY(r rpc.RegimeHYGSPYDivergence) string { return regimecore.BandForHYGSPY(r) }
func bandForCreditSpreads(r rpc.RegimeCreditSpreads) string {
	return regimecore.BandForCreditSpreads(r)
}
func bandForFundingStress(r rpc.RegimeFundingStress) string {
	return regimecore.BandForFundingStress(r)
}
func bandForUSDJPY(r rpc.RegimeUSDJPY) string   { return regimecore.BandForUSDJPY(r) }
func bandForGamma(r rpc.RegimeGammaZero) string { return regimecore.BandForGamma(r) }
func bandForBreadth(r rpc.RegimeBreadth) string { return regimecore.BandForBreadth(r) }
func classifyFundingStressBand(spreadBps, rise5Bps *float64) string {
	return regimecore.ClassifyFundingStressBand(spreadBps, rise5Bps)
}
func classifyVolOfVolBand(vvix, rise5d *float64) string {
	return regimecore.ClassifyVolOfVolBand(vvix, rise5d)
}
func gatewayAsOf(now time.Time, status, dataType, source string, qs ...*rpc.Quality) *rpc.RegimeAsOfSummary {
	return regimecore.GatewayAsOf(now, status, dataType, source, qs...)
}
func hygSPYRowAsOf(now time.Time, r rpc.RegimeHYGSPYDivergence) *rpc.RegimeAsOfSummary {
	return regimecore.HYGSPYRowAsOf(now, r)
}
func regimeHistoryCurrent(bars []ibkrlib.HistoricalBar, now time.Time) bool {
	return regimecore.HistoryCurrent(bars, now)
}
func regimeHistoryMinBars(days int) int { return regimecore.HistoryMinBars(days) }
func range52WFromBars(bars []ibkrlib.HistoricalBar, last float64, now time.Time) *rpc.RegimeRange52W {
	return regimecore.Range52WFromBars(bars, last, now)
}
func range52WFromSeries(points []regimeSeriesPoint, last float64, now time.Time) *rpc.RegimeRange52W {
	return regimecore.Range52WFromSeries(points, last, now)
}
func breadthCadenceClass(res *rpc.RegimeSnapshotResult, now time.Time) string {
	return regimecore.BreadthCadenceClass(res, now)
}
func gammaCadenceClass(res *rpc.RegimeSnapshotResult, now time.Time) string {
	return regimecore.GammaCadenceClass(res, now)
}
func usdJpyCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return regimecore.USDJPYCadenceClass(res, nowNY)
}
func vixTermCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return regimecore.VIXTermCadenceClass(res, nowNY)
}
func volOfVolCadenceClass(res *rpc.RegimeSnapshotResult, nowNY time.Time) string {
	return regimecore.VolOfVolCadenceClass(res, nowNY)
}
func volOfVolNextDue(res *rpc.RegimeSnapshotResult, nowNY time.Time) *time.Time {
	return regimecore.VolOfVolNextDue(res, nowNY)
}
func vix3mDisseminating(nowNY time.Time) bool { return regimecore.VIX3MDisseminating(nowNY) }
func vix3mLastDisseminationWindow(now time.Time) (time.Time, time.Time, bool) {
	return regimecore.VIX3MLastDisseminationWindow(now)
}
func vix3mCarryWithinTolerance(row rpc.RegimeVIXTerm, nowNY time.Time) bool {
	return regimecore.VIX3MCarryWithinTolerance(row, nowNY)
}
func vix3mTickQuality(observedAt, now time.Time, dataType string) *rpc.Quality {
	return regimecore.VIX3MTickQuality(observedAt, now, dataType)
}
func vixTermPublicationPending(res *rpc.RegimeSnapshotResult, nowNY time.Time) (regimePublicationPending, bool) {
	return regimecore.VIXTermPublicationPending(res, nowNY)
}
func volOfVolPublicationPending(res *rpc.RegimeSnapshotResult, nowNY time.Time) (regimePublicationPending, bool) {
	return regimecore.VolOfVolPublicationPending(res, nowNY)
}
func nyDateNow() time.Time                       { return regimecore.NYDateNow() }
func nyTime(t time.Time) time.Time               { return regimecore.NYTime(t) }
func usEquityRTHOpen(now time.Time) bool         { return regimecore.USEquityRTHOpen(now) }
func nyTradingSessionKey(nowNY time.Time) string { return regimecore.NYTradingSessionKey(nowNY) }
func fetchCBOEVIX3MSeries(ctx context.Context) ([]regimeSeriesPoint, error) {
	return regimecore.FetchCBOEVIX3MSeries(ctx)
}
func fetchCBOEVVIXSeries(ctx context.Context) ([]regimeSeriesPoint, error) {
	return regimecore.FetchCBOEVVIXSeries(ctx)
}
func fetchOfficialRegimeSeries(ctx context.Context, seriesID string) ([]regimeSeriesPoint, error) {
	return regimecore.FetchOfficialRegimeSeries(ctx, seriesID)
}
func fetchCSVSeries(ctx context.Context, endpoint, valueColumn, dateLayout string) ([]regimeSeriesPoint, error) {
	return regimecore.FetchCSVSeries(ctx, endpoint, valueColumn, dateLayout)
}
func fetchTreasury13WeekBill(ctx context.Context) ([]regimeSeriesPoint, error) {
	return regimecore.FetchTreasury13WeekBill(ctx)
}
func treasuryBillMonths(now time.Time) [2]string  { return regimecore.TreasuryBillMonths(now) }
func treasuryBillRatesXMLURL(month string) string { return regimecore.TreasuryBillRatesXMLURL(month) }
func latestSeriesPoint(points []regimeSeriesPoint) (regimeSeriesPoint, bool) {
	return regimecore.LatestSeriesPoint(points)
}
func laggedSeriesPoint(points []regimeSeriesPoint, observationsBack int) (regimeSeriesPoint, bool) {
	return regimecore.LaggedSeriesPoint(points, observationsBack)
}
func latestSeriesPointAtOrBefore(points []regimeSeriesPoint, day time.Time, slackDays int) (regimeSeriesPoint, bool) {
	return regimecore.LatestSeriesPointAtOrBefore(points, day, slackDays)
}
func seriesObservationAge(date, now time.Time) time.Duration {
	return regimecore.SeriesObservationAge(date, now)
}
func regimeSeriesPublisher(seriesID string) string { return regimecore.SeriesPublisher(seriesID) }
func regimeSeriesSourceFailure(err error, at time.Time) rpc.SourceFailure {
	return regimecore.SeriesSourceFailure(err, at)
}
func newRegimeHistoryCache(dir string, logWarnf func(format string, args ...any)) *regimeHistoryCache {
	return regimecore.NewHistoryCache(dir, logWarnf)
}
func regimeHistoryCacheDefaultDir() (string, error) { return regimecore.HistoryCacheDefaultDir() }
func newRegimeSeriesCache(dir string, warnf func(format string, args ...any)) *regimeSeriesCache {
	return regimecore.NewSeriesCache(dir, warnf)
}
func regimeSeriesCacheDefaultDir() (string, error) { return regimecore.SeriesCacheDefaultDir() }
func loadRegimeSnapshotCache(ctx context.Context, daemonCtx context.Context, store regimecore.SnapshotStateStore, opts regimeSnapshotCacheOptions) (*regimeSnapshotCache, error) {
	return regimecore.LoadSnapshotCache(ctx, daemonCtx, store, opts)
}
func encodeRegimeSnapshotDocument(snapshot *rpc.RegimeSnapshotResult) ([]byte, rpc.Fingerprint, error) {
	return regimecore.EncodeSnapshotDocument(snapshot)
}
func decodeRegimeSnapshotDocument(raw []byte) (*rpc.RegimeSnapshotResult, error) {
	return regimecore.DecodeSnapshotDocument(raw)
}
func materializeRegimeSnapshotCacheView(view regimeSnapshotCacheView, raw []byte) (regimeSnapshotCacheView, error) {
	return regimecore.MaterializeSnapshotCacheView(view, raw)
}
