// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/regimequality"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// handleRegimeSnapshot fans out fetches for all risk-regime
// dashboard indicators in parallel and assembles one consolidated
// envelope. Per-indicator failures are localised — a stale VIX feed
// doesn't fail the whole call; the affected row carries
// Status="error" or "unavailable" with a notes string the consumer
// can render.
//
// This is the surface the dashboard generator and the MCP
// natural-language interface call. The daemon attaches compact
// spec-default band metadata so JSON/MCP clients can read one stable
// agent surface, while the raw measurements remain present for
// renderers that want to apply their own thresholds.
//
// Dealer gamma is daemon-prewarmed after gateway startup. During option RTH,
// a successful last-good refreshes behind the served value on the cache's
// 15-minute soft TTL; outside RTH automatic refresh is not due. A cold cache
// still returns Status="computing" plus an ETA once work is in flight.
//
// USD/JPY and breadth may surface
// Status="unavailable" depending on classifySymbol coverage at
// snapshot time — see the per-indicator notes for the disposition.
func (s *Server) handleRegimeSnapshot(ctx context.Context, _ *rpc.Request) (*rpc.RegimeSnapshotResult, error) {
	brokerScope := s.currentBrokerStateScope()
	if s.regime.regimeSnapshots == nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(errors.New("regime snapshot authority is not attached"))
	}
	if err := s.repairRegimeSnapshotProjections(ctx); err != nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(err)
	}
	view, err := s.regime.regimeSnapshots.Serve(ctx, s.acquireRegimeSnapshot)
	if err != nil {
		return nil, err
	}
	if view.Snapshot == nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(regimecore.ErrSnapshotRefreshIncomplete)
	}
	s.observeRegimeAlertShadow(ctx, view.Snapshot, brokerScope)
	return view.Snapshot, nil
}

func (s *Server) repairRegimeSnapshotProjections(ctx context.Context) error {
	pending, _ := s.regime.regimeSnapshots.ProjectionFailure()
	if !pending {
		return nil
	}
	s.regime.regimeProjectionRepairMu.Lock()
	defer s.regime.regimeProjectionRepairMu.Unlock()
	pending, revision := s.regime.regimeSnapshots.ProjectionFailure()
	if !pending {
		return nil
	}
	if err := s.reconcileRegimeSnapshotProjections(ctx, s.regime.regimeSnapshots); err != nil {
		return fmt.Errorf("repair regime snapshot projection revision %d: %w", revision, err)
	}
	return s.regime.regimeSnapshots.MarkProjectionRepaired(revision)
}

// acquireRegimeSnapshot performs one market-data fan-out and finalizes its
// classified semantics. It is the only path allowed to tick streaks, latch
// rulebook state, journal a decision, or update status quality, and it does so
// only after all eight workers returned before the acquisition deadline.
func (s *Server) acquireRegimeSnapshot(ctx context.Context) (*rpc.RegimeSnapshotResult, bool, regimecore.SnapshotAfterPublishFunc, error) {
	reads := s.brokerReads()
	if reads == nil {
		return nil, false, nil, s.sessionUnavailableError()
	}

	sources := publicRegimeSources()
	if s.testSeams.regimeSourcesForTest != nil {
		sources = *s.testSeams.regimeSourcesForTest
	}
	deps := productionRegimeDeps(reads, sources, s.regimeDependencyWarnf, s.regime.regimeSeries, s.regime.regimeHistory, time.Now)
	outcome := deps.readRows(
		ctx,
		func(c context.Context) rpc.RegimeGammaZero {
			if s.notServedHere(api.GammaZeroSPX.Name) {
				// The gamma read needs option chains this broker does not serve.
				deps.gaps.Add(regimecore.GammaInput, broker.ErrNotSupplied)
			}
			return fetchRegimeGamma(c, s)
		},
		func(c context.Context) rpc.RegimeBreadth {
			envelope, err := s.handleBreadthSPX(c, &rpc.Request{
				Method: rpc.MethodBreadthSPX,
				Params: json.RawMessage(`{}`),
			})
			return regimecore.BreadthRow(envelope, err, time.Now)
		},
		s.regimeContentionMessage,
	)
	res := outcome.Snapshot
	if !outcome.Complete {
		return res, false, nil, nil
	}
	if s.regime.regimeSnapshots != nil {
		if view, err := s.regime.regimeSnapshots.Current(); err == nil {
			carryVIXTermFromLastGood(res, view.Snapshot, res.AsOf)
		}
	}
	// Official-calendar tape session, stamped once from the snapshot clock so
	// lifecycle gating, the decisions journal, and every serve surface read
	// the same classification. Closed dates bar frozen SPY/VIX prints from
	// entering or holding tape-driven lifecycle stages (fail-open when empty).
	res.TapeSessionState, res.TapeSessionReason, res.TapeNextOpen = rpc.TapeSessionFor(res.AsOf)
	// Classification + confirmation policy run once, here: band (with
	// red-exit hysteresis), streak tick, cadence freshness, and
	// eligibility per row. Every downstream consumer — composite,
	// lifecycle, CLI, Stress, SPA — reads the served results
	// (internal-docs/design/regime-calibration.md).
	evaluatedStreaks := s.regime.streaks
	if s.regime.streaks != nil {
		evaluatedStreaks = s.regime.streaks.CloneForRegimeEvaluation()
	}
	policies := regimecore.ApplyStreaks(res, evaluatedStreaks)
	regimecore.AnnotateMetadata(res, policies)
	// Cluster tallies via the shared rpc combination. The verdict needs
	// the lifecycle stage (single wording table), so it is assigned after
	// the lifecycle below.
	res.Composite = regimecore.BuildComposite(res)
	res.Summary = regimecore.BuildSummary(res)
	res.WarningDetails = append(regimecore.BuildWarnings(res), regimecore.GapWarnings(reads.Kind(), deps.gaps)...)
	res.DataQuality = regimequality.Of(res)
	res.SourceHealth = regime.BuildSourceHealth(res, res.AsOf)
	res.Lifecycle = regime.BuildLifecycle(res)
	res.Composite.Verdict = regime.Headline(res.Composite, res.Lifecycle.Stage)
	res.Summary.Label = res.Composite.Verdict
	res.Posture = regime.BuildPosture(res)
	res.Fingerprint = rpc.BuildRegimeFingerprint(res)
	afterPublish := func(publishContext context.Context, publication regimecore.SnapshotPublication) error {
		return s.commitRegimeSnapshotProjections(publishContext, res, evaluatedStreaks, publication)
	}
	return res, true, afterPublish, nil
}

// regimeContentionMessage produces the partial-envelope ErrorMessage
// for the regime fan-out's deadline-fired branch. Reads
// s.backgroundTasks() so the message names the daemon-internal task
// that was running when the deadline fired, rather than the generic
// v0.27.6 hedge "concurrent breadth/gamma work".
//
// Called fresh at deadline-fired time so the names reflect the state
// at that moment, not a stale snapshot from handler entry. The
// empty-list case falls through to a gateway-side hedge — the
// daemon couldn't identify an internal cause, so the contention is
// somewhere else (rate-limit headroom, market-data farm).
func (s *Server) regimeContentionMessage() string {
	tasks := s.backgroundTasks()
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		// The current acquisition is itself advertised so the idle watcher
		// keeps the daemon alive. It is not contention with itself and must not
		// appear in its own timeout diagnosis.
		if task.Name != "regime-refresh" {
			names = append(names, task.Name)
		}
	}
	if len(names) == 0 {
		return "regime fan-out exceeded handler deadline (gateway-side timeout; no daemon-internal contention detected)"
	}
	return fmt.Sprintf("regime fan-out exceeded handler deadline (contended with daemon-internal task(s): %s)", strings.Join(names, ", "))
}

// runRegimeFanout drives the regime fetchers in parallel and
// returns a consolidated envelope. The function honours ctx's deadline:
// any fetcher that hasn't returned by ctx.Done is surfaced as
// Status=error in the envelope rather than blocking the handler.
//
// Why this exists — pre-v0.27.6 the orchestration used a plain
// wg.Wait() which would hang the handler indefinitely if any one
// fetcher's goroutine blocked past the ctx deadline (e.g. an HMDS
// history fetch queued behind breadth's cold-start fan-out, since the
// pre-collapse FetchHistoricalDailyBars didn't honour parent ctx). The CLI
// then timed out at its own 60 s budget and the user saw
// "regime: context deadline exceeded" — the symptom that motivated v0.27.6.
//
// Lingering goroutines exit cleanly: the buffered results channel
// (cap equals fetcher count) accepts late sends without blocking; the late values are
// garbage-collected once the caller has returned. Gateway slots stay
// held only as long as the per-call timeouts the fetchers already set
// on their own derived contexts (productionRegimeDeps uses
// FetchHistoricalDailyBars, which respects them).
//
// contentionMsg is called fresh at the deadline-fired branch to
// produce the partial-envelope ErrorMessage. Production wires it to
// Server.regimeContentionMessage so the message names the daemon-
// internal task(s) running at deadline time; tests pass a fixed
// closure.
//
// The function is package-private and takes the closures so tests
// can drive it without constructing a full Server fixture — see
// TestRunRegimeFanout_ReturnsOnCtxDoneWithPartialEnvelope and
// TestRunRegimeFanout_PartialEnvelopeUsesContentionMessage.
type regimeFanoutOutcome struct {
	Snapshot *rpc.RegimeSnapshotResult
	Complete bool
}

// readRows reads the eight rows in parallel: the six the reader owns, and
// gamma and breadth, which their own producers serve.
func (deps *regimeDeps) readRows(
	ctx context.Context,
	gamma func(context.Context) rpc.RegimeGammaZero,
	breadth func(context.Context) rpc.RegimeBreadth,
	contentionMsg func() string,
) regimeFanoutOutcome {
	return runRegimeFanoutOutcome(
		ctx,
		func(c context.Context) rpc.RegimeVIXTerm { return fetchRegimeVIXTerm(c, deps) },
		func(c context.Context) rpc.RegimeVolOfVol { return fetchRegimeVolOfVol(c, deps) },
		func(c context.Context) rpc.RegimeHYGSPYDivergence { return fetchRegimeHYGSPY(c, deps) },
		func(c context.Context) rpc.RegimeCreditSpreads { return fetchRegimeCreditSpreads(c, deps) },
		func(c context.Context) rpc.RegimeFundingStress { return fetchRegimeFundingStress(c, deps) },
		func(c context.Context) rpc.RegimeUSDJPY { return fetchRegimeUSDJPY(c, deps) },
		gamma,
		breadth,
		contentionMsg,
		deps.now,
	)
}

func runRegimeFanoutOutcome(
	ctx context.Context,
	vix func(context.Context) rpc.RegimeVIXTerm,
	volOfVol func(context.Context) rpc.RegimeVolOfVol,
	hyg func(context.Context) rpc.RegimeHYGSPYDivergence,
	creditSpreads func(context.Context) rpc.RegimeCreditSpreads,
	fundingStress func(context.Context) rpc.RegimeFundingStress,
	usdjpy func(context.Context) rpc.RegimeUSDJPY,
	gamma func(context.Context) rpc.RegimeGammaZero,
	breadth func(context.Context) rpc.RegimeBreadth,
	contentionMsg func() string,
	now func() time.Time,
) regimeFanoutOutcome {
	res := &rpc.RegimeSnapshotResult{
		SpecDoc: "https://osauer.dev/canary/docs/internals/regime-dashboard.html",
	}

	type regimeRow struct {
		kind string
		v    any
	}
	results := make(chan regimeRow, 8)
	go func() { results <- regimeRow{"vix", vix(ctx)} }()
	go func() { results <- regimeRow{"vol_of_vol", volOfVol(ctx)} }()
	go func() { results <- regimeRow{"hyg", hyg(ctx)} }()
	go func() { results <- regimeRow{"credit_spreads", creditSpreads(ctx)} }()
	go func() { results <- regimeRow{"funding_stress", fundingStress(ctx)} }()
	go func() { results <- regimeRow{"usdjpy", usdjpy(ctx)} }()
	go func() { results <- regimeRow{"gamma", gamma(ctx)} }()
	go func() { results <- regimeRow{"breadth", breadth(ctx)} }()

	received := make(map[string]bool, 8)
	deadlineFired := false
	for len(received) < 8 && !deadlineFired {
		select {
		case r := <-results:
			switch r.kind {
			case "vix":
				res.VIXTermStructure = r.v.(rpc.RegimeVIXTerm)
			case "vol_of_vol":
				res.VolOfVol = r.v.(rpc.RegimeVolOfVol)
			case "hyg":
				res.HYGSPYDivergence = r.v.(rpc.RegimeHYGSPYDivergence)
			case "credit_spreads":
				res.CreditSpreads = r.v.(rpc.RegimeCreditSpreads)
			case "funding_stress":
				res.FundingStress = r.v.(rpc.RegimeFundingStress)
			case "usdjpy":
				res.USDJPY = r.v.(rpc.RegimeUSDJPY)
			case "gamma":
				res.GammaZero = r.v.(rpc.RegimeGammaZero)
			case "breadth":
				res.Breadth = r.v.(rpc.RegimeBreadth)
			}
			received[r.kind] = true
		case <-ctx.Done():
			deadlineFired = true
		}
	}
	if deadlineFired {
		// Fill any rows that didn't complete with an honest error
		// envelope so the wire payload is never half-filled. In
		// practice the laggard is usually one of the quote/history or
		// official daily-file rows — gamma and breadth mostly read
		// in-memory state — but we cover every row defensively.
		exceededMsg := contentionMsg()
		if !received["vix"] {
			res.VIXTermStructure = rpc.RegimeVIXTerm{Notes: vixTermNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["vol_of_vol"] {
			res.VolOfVol = rpc.RegimeVolOfVol{Symbol: "VVIX", Notes: volOfVolNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["hyg"] {
			res.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{Notes: hygSpyNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["credit_spreads"] {
			res.CreditSpreads = rpc.RegimeCreditSpreads{Notes: creditSpreadsNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["funding_stress"] {
			res.FundingStress = rpc.RegimeFundingStress{Notes: fundingStressNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["usdjpy"] {
			res.USDJPY = rpc.RegimeUSDJPY{Symbol: "USD.JPY", Notes: usdJpyNotes, Status: rpc.RegimeStatusError, ErrorMessage: exceededMsg}
		}
		if !received["gamma"] {
			res.GammaZero = rpc.RegimeGammaZero{
				Notes:  gammaNotes(),
				Status: rpc.RegimeStatusError,
				Envelope: rpc.GammaZeroSPXResult{
					Status: rpc.GammaZeroStatusError,
					Error:  exceededMsg,
				},
			}
		}
		if !received["breadth"] {
			res.Breadth = regimecore.BreadthRow(nil, context.DeadlineExceeded, now)
		}
	}

	res.AsOf = now()
	return regimeFanoutOutcome{Snapshot: res, Complete: !deadlineFired && len(received) == 8}
}

// regimeDeps is the dependency surface the deps-driven indicators share:
// VIX term, vol-of-vol, HYG/SPY, credit spreads, funding stress and USD/JPY.
// It exists for two concrete reasons:
//
//  1. The fetchers read broker quotes, daily bars and the official and Cboe
//     series through these seams, so a single struct keeps the call sites
//     uniform.
//  2. The unit tests need to drive each fetcher with canned data
//     without spinning up a real daemon or gateway connection.
//
// logWarnf is the operator-visible signal for partial failures:
// snapshot subscribe errors, history-bar fetch errors, insufficient-bar
// truncations, and history-close fallback use land here rather than getting
// silently swallowed. A null or degraded field in the returned envelope only
// tells the consumer *that* live data is missing; the daemon log tells them
// *why*. Tests inject a capture closure to assert the right diagnostic landed.
//
// snapshotWith52WHigh is the SPY-specific seam: the default snapshot
// path returns on the first price tick, too fast for IBKR's Misc
// Stats tick 165 (Week-range highs/lows) to arrive. The HYG/SPY row
// shows that live 52w high; its band reads the high of SPY's settled
// daily bars instead (rpc.HYGSPYCloseBand).
//
// Gamma and breadth already delegate to their own
// handlers (handleGammaZeroSPX, handleBreadthSPX); they don't need a
// deps struct because they already have a server-level seam.
type regimeDeps struct {
	// snapshot returns price + previous regular-session close (tick 9) +
	// gateway data-type + the tick observation instant. PrevClose is the same
	// anchor tick 9 emits alongside the price triple — surfacing it here lets
	// the dashboard header carry day-over-day change for SPY and VIX without a
	// second subscribe. PrevClose is 0 when the gateway didn't deliver tick 9
	// in the budget; callers must distinguish "not arrived" from "zero".
	//
	// The observation instant is what the per-scalar quality stamps carry, so
	// a live subscription that has gone quiet reads as a growing age instead
	// of snapshot-build time. Zero means no tick ever arrived, and stays a
	// missing as_of rather than becoming a fresh one.
	snapshot            func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice
	snapshotWith52WHigh func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice
	// history takes ctx instead of an explicit timeout so cancellation
	// from handleRegimeSnapshot's outer deadline propagates into the
	// HMDS fetch. The fetcher wraps each call in context.WithTimeout
	// for its own per-call budget; canceling either the parent ctx or
	// the per-call ctx unblocks the call. See v0.27.6 changelog for
	// the bug class this guards against.
	history func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error)
	// settledHistory is history with a bar of an unsettled session left out,
	// judged by when the cached copy was fetched; nil falls back to history
	// read as fetched now.
	settledHistory func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error)
	officialSeries func(ctx context.Context, seriesID string) ([]regimecore.SeriesPoint, error)
	vvixSeries     func(ctx context.Context) ([]regimecore.SeriesPoint, error)
	vix3mSeries    func(ctx context.Context) ([]regimecore.SeriesPoint, error)
	logWarnf       func(format string, args ...any)
	// gaps collects the inputs the broker does not supply; nil in tests that
	// build their own deps.
	gaps *regimecore.Gaps
	// now is the fetchers' clock. Tests pin it so
	// calendar-keyed behavior (the closed-date day-change pin, the
	// off-hours banding branch) is deterministic regardless of when the
	// suite runs.
	now func() time.Time
}

// productionRegimeDeps wires the deps struct to the broker connection. Each
// input is named by symbol and kind (regimecore.InputInstrument): IBKR reads it by
// symbol as it always has, and a broker that does not supply the kind answers
// without a request, which the snapshot marks unsupplied.
func productionRegimeDeps(reads broker.Reads, sources regimeSources, logWarnf func(format string, args ...any), seriesCache *regimecore.SeriesCache, historyCache *regimecore.HistoryCache, now func() time.Time) *regimeDeps {
	officialSeries := sources.official
	vvixSeries := sources.vvix
	vix3mSeries := sources.vix3m
	if seriesCache != nil {
		officialSeries = func(ctx context.Context, seriesID string) ([]regimecore.SeriesPoint, error) {
			return seriesCache.Fetch(ctx, seriesID, sources.official)
		}
		if sources.vvix != nil {
			vvixSeries = func(ctx context.Context) ([]regimecore.SeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VVIX", func(ctx context.Context, _ string) ([]regimecore.SeriesPoint, error) {
					return sources.vvix(ctx)
				})
			}
		}
		if sources.vix3m != nil {
			vix3mSeries = func(ctx context.Context) ([]regimecore.SeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VIX3M", func(ctx context.Context, _ string) ([]regimecore.SeriesPoint, error) {
					return sources.vix3m(ctx)
				})
			}
		}
	}
	look := func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		return reads.BriefQuote(ctx, regimecore.InputInstrument(symbol), fields, timeout, done)
	}
	gaps := &regimecore.Gaps{}
	noted := func(sym string, q quotes.BriefPrice) quotes.BriefPrice {
		gaps.Add(sym, q.Refusal)
		return q
	}
	return &regimeDeps{
		snapshot: func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice {
			return noted(sym, quotes.BriefPriceOf(quotes.ReadTicksFrom(ctx, look, sym, timeout, logWarnf)))
		},
		snapshotWith52WHigh: func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice {
			return noted(sym, quotes.ReadWith52WeekHigh(ctx, look, sym, timeout, logWarnf))
		},
		history: func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
			fetch := regimeDailyBars(reads)
			var bars []ibkrlib.HistoricalBar
			var err error
			if historyCache != nil {
				bars, err = historyCache.Fetch(ctx, sym, days, fetch)
			} else {
				bars, err = fetch(ctx, sym, days)
			}
			gaps.Add(sym, quotes.BrokerRefusal(err))
			return bars, err
		},
		settledHistory: func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
			at := now()
			bars, fetched, err := regimeSettledFetch(ctx, historyCache, reads, sym, days, at)
			gaps.Add(sym, quotes.BrokerRefusal(err))
			return settledBarsAt(bars, fetched, at), err
		},
		gaps:           gaps,
		officialSeries: officialSeries,
		vvixSeries:     vvixSeries,
		vix3mSeries:    vix3mSeries,
		logWarnf:       logWarnf,
		now:            now,
	}
}

// regimeSources are the regime inputs that read no broker: the official
// series (FRED, the Federal Reserve, Treasury) and Cboe's VVIX and VIX3M
// closes.
type regimeSources struct {
	official    func(ctx context.Context, seriesID string) ([]regimecore.SeriesPoint, error)
	vvix, vix3m func(ctx context.Context) ([]regimecore.SeriesPoint, error)
}

// publicRegimeSources read the public sites; a test daemon swaps in its own
// through Server.regimeSourcesForTest so no test reaches the network.
func publicRegimeSources() regimeSources {
	return regimeSources{
		official: regimecore.FetchOfficialRegimeSeries,
		vvix:     regimecore.FetchCBOEVVIXSeries,
		vix3m:    regimecore.FetchCBOEVIX3MSeries,
	}
}

// regimeDailyBars reads a regime input's daily bars through the broker
// connection, in the shape the regime's caches hold.
func regimeDailyBars(reads broker.Reads) func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	return func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
		if reads == nil {
			return nil, errors.New("no broker connection")
		}
		bars, err := reads.DailyBars(ctx, regimecore.InputInstrument(sym), days)
		return brokerIBKR.ToHistoricalBars(bars), err
	}
}

// ----------------------------------------------------------------------------
// Per-indicator fetchers. Each one returns a fully-populated row even on
// failure — the regime envelope never carries nil sub-objects.

// boundedSnapshot bounds the wall time of deps.snapshot to ~budget+1s,
// regardless of whether deps.snapshot itself honours ctx all the way
// down. Kept as defense-in-depth after F-26 closed the structural gap
// that originally motivated it.
//
// History:
//
//   - v0.27.5 fixed a hard hang in SubscribeMarketData.
//   - v0.27.6 stopped a 45s envelope-level deadline from clobbering one-row
//     errors so a slow leg surfaced cleanly.
//   - v0.27.9 added this wrapper because the inner pkg/ibkr.acquireMarketDataSlot
//     used Connection.ctx, not the caller's ctx — a fetcher that hit slot
//     exhaustion would block past its 5s budget (the inner ibkrpoll.Until never
//     ran because SubscribeMarketData never returned) and only bail at the
//     orchestrator's 45s handler ctx. The wrapper races deps.snapshot in a
//     goroutine and returns zeros after budget+1s regardless of inner ctx
//     honouring.
//   - F-26 (v0.27.11) threaded ctx through SubscribeMarketData →
//     RequestMarketDataWithContract → acquireMarketDataSlot so the budget
//     is enforced at the slot-acquire layer. The inner code now honours
//     ctx end-to-end and this wrapper is no longer load-bearing.
//
// We keep the wrapper anyway: it costs nothing in the happy path (the
// timer fires only after budget+1s, well past inner completion) and
// catches future regressions in either the slot path or any other
// inner code that might block past its declared budget.
//
// If the goroutine times out it leaks until it returns naturally;
// callers map zero values to a row-level "no spot tick" status.
var boundedSnapshotSlack = time.Second

func boundedSnapshot(ctx context.Context, deps *regimeDeps, sym string, budget time.Duration) quotes.BriefPrice {
	return boundedSnapshotCall(ctx, budget, func() quotes.BriefPrice { return deps.snapshot(ctx, sym, budget) })
}

// boundedSnapshotWith52WHigh is the boundedSnapshot wrapper for the
// snapshotWith52WHigh dep variant. Same rationale and structure.
func boundedSnapshotWith52WHigh(ctx context.Context, deps *regimeDeps, sym string, budget time.Duration) quotes.BriefPrice {
	return boundedSnapshotCall(ctx, budget, func() quotes.BriefPrice { return deps.snapshotWith52WHigh(ctx, sym, budget) })
}

func boundedSnapshotCall(ctx context.Context, budget time.Duration, call func() quotes.BriefPrice) quotes.BriefPrice {
	resCh := make(chan quotes.BriefPrice, 1)
	go func() { resCh <- call() }()
	// Slack over budget so the dep has a chance to return its own deadline
	// error before we bail. The slack matters when the inner code DOES
	// honour ctx — without it, we'd race the inner deadline and lose,
	// returning zeros instead of the inner path's classified result.
	select {
	case got := <-resCh:
		return got
	case <-time.After(budget + boundedSnapshotSlack):
		return quotes.BriefPrice{}
	case <-ctx.Done():
		return quotes.BriefPrice{}
	}
}

// ----------------------------------------------------------------------------
// Closed-date day-change pinning.
//
// On official non-trading dates (weekends, holidays) the gateway keeps
// serving SPY/VIX snapshots, but the two inputs behind the dashboard's
// day-change fields, the last print and the tick-9 previous-close anchor,
// can each reset independently while the market is closed (nightly gateway
// restart, resubscribes, frozen-mode snapshot differences). The rendered
// pair is then a mixture no market ever printed: one index can read +0.00%
// because its anchor rolled forward while the other still shows the last
// session's move. On closed dates the change fields therefore pin to the
// official daily closes of the last two completed sessions, and the
// *_change_basis contract fields say which sessions the number spans. When
// those closes can't be resolved the fields stay nil. Trading dates
// (including pre/post hours) are untouched: extended-hours prints are live
// information and the tape row exists to catch them.
//
// The closed-date key is rpc.TapeSessionFor, the same official-calendar
// authority the Stress read's session-aware severity demotion uses, so value
// pinning and severity demotion always agree on what a closed date is.

// regimeTapePinLookbackDays is the calendar-day window for the
// closed-date pin's daily-bar fetch. Two completed sessions need ~4
// calendar days; 15 rides out holiday clusters, and the window gets its
// own regimecore.HistoryCache entry, so closed-date reads cost at most one
// HMDS call per symbol per cache freshness window.
const regimeTapePinLookbackDays = 15

// regimePrevSessionDates returns the last n completed US-equity trading
// session dates strictly before now's market-local date, newest first,
// as YYYY-MM-DD strings. Same day-by-day walkback as
// previousClose in quoterow; 21 calendar days of slack
// covers holiday clusters. Nil when the calendar can't resolve n
// sessions — callers treat that as pin-unavailable.
func regimePrevSessionDates(now time.Time, n int) []string {
	cal := marketcal.New()
	sess, err := cal.SessionAt(marketcal.MarketUSEquity, now)
	if err != nil {
		return nil
	}
	loc, err := time.LoadLocation(sess.Timezone)
	if err != nil {
		return nil
	}
	local := now.In(loc)
	var out []string
	for i := 1; i <= 21 && len(out) < n; i++ {
		day := local.AddDate(0, 0, -i).Format("2006-01-02")
		res, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: day, Days: 1})
		if err != nil {
			continue
		}
		if s := res.Session.State; s == marketcal.StateRegular || s == marketcal.StateEarlyClose {
			out = append(out, day)
		}
	}
	if len(out) < n {
		return nil
	}
	return out
}

// regimeTapePin carries the official closes behind a pinned day change.
type regimeTapePin struct {
	last, prev         float64
	lastDate, prevDate string
	basis              string
}

// regimeClosedDateTapePin resolves sym's official daily closes for the
// last two completed sessions, matching bars by exact session date so a
// stale series (or an early partial next-session bar) yields an honest
// miss instead of a wrong-session change. reason is the calendar's
// closed-date label ("weekend", a holiday name) for the basis string.
func regimeClosedDateTapePin(ctx context.Context, deps *regimeDeps, sym string, now time.Time, reason string) (regimeTapePin, bool) {
	if deps == nil || deps.history == nil {
		return regimeTapePin{}, false
	}
	dates := regimePrevSessionDates(now, 2)
	if dates == nil {
		warnDeps(deps, "regime: %s closed-date day change: calendar could not resolve the last two sessions", sym)
		return regimeTapePin{}, false
	}
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := deps.history(hctx, sym, regimeTapePinLookbackDays)
	hcancel()
	if err != nil {
		warnDeps(deps, "regime: %s closed-date day change: history fetch failed: %v", sym, err)
		return regimeTapePin{}, false
	}
	pin := regimeTapePin{lastDate: dates[0], prevDate: dates[1]}
	for _, bar := range bars {
		switch regimecore.HistoryBarSessionDate(bar) {
		case pin.lastDate:
			pin.last = bar.Close
		case pin.prevDate:
			pin.prev = bar.Close
		}
	}
	if pin.last <= 0 || pin.prev <= 0 {
		warnDeps(deps, "regime: %s closed-date day change: official closes %s/%s not in %d-bar history; withholding day change", sym, pin.prevDate, pin.lastDate, len(bars))
		return regimeTapePin{}, false
	}
	if reason == "" {
		reason = "market closed"
	}
	pin.basis = fmt.Sprintf("official closes %s → %s (%s)", pin.prevDate, pin.lastDate, reason)
	return pin, true
}
