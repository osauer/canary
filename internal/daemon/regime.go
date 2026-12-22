// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/breadth/spx"
	"github.com/osauer/canary/v4/internal/broker"
	brokerIBKR "github.com/osauer/canary/v4/internal/broker/ibkr"
	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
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
	if s.regime.regimeSnapshots != nil {
		if err := s.repairRegimeSnapshotProjections(ctx); err != nil {
			return nil, regimecore.NewSnapshotCacheUnavailableError(err)
		}
		view, err := s.regime.regimeSnapshots.Serve(ctx, s.acquireRegimeSnapshot)
		if err != nil {
			return nil, err
		}
		if view.Snapshot == nil {
			return nil, regimecore.NewSnapshotCacheUnavailableError(errRegimeSnapshotRefreshIncomplete)
		}
		s.observeRegimeAlertShadow(ctx, view.Snapshot, brokerScope)
		return view.Snapshot, nil
	}

	// Legacy unit fixtures may construct Server directly without attaching
	// daemon.db. They still exercise acquisition, but production never reaches
	// this branch because Start binds the authority before publishing the RPC
	// socket.
	res, complete, afterPublish, err := s.acquireRegimeSnapshot(ctx)
	if err == nil && complete && afterPublish != nil {
		err = afterPublish(ctx, regimeSnapshotPublication{PublishedAt: res.AsOf, Fingerprint: res.Fingerprint})
	}
	if err == nil && res != nil {
		s.observeRegimeAlertShadow(ctx, res, brokerScope)
	}
	return res, err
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
func (s *Server) acquireRegimeSnapshot(ctx context.Context) (*rpc.RegimeSnapshotResult, bool, regimeSnapshotAfterPublishFunc, error) {
	reads := s.brokerReads()
	if reads == nil {
		return nil, false, nil, s.sessionUnavailableError()
	}

	sources := publicRegimeSources
	if s.testSeams.regimeSourcesForTest != nil {
		sources = *s.testSeams.regimeSourcesForTest
	}
	deps := productionRegimeDeps(reads, sources, s.regimeDependencyWarnf, s.regime.regimeSeries, s.regime.regimeHistory)
	outcome := runRegimeFanoutOutcome(
		ctx,
		func(c context.Context) rpc.RegimeVIXTerm { return fetchRegimeVIXTerm(c, deps) },
		func(c context.Context) rpc.RegimeVolOfVol { return fetchRegimeVolOfVol(c, deps) },
		func(c context.Context) rpc.RegimeHYGSPYDivergence { return fetchRegimeHYGSPY(c, deps) },
		func(c context.Context) rpc.RegimeCreditSpreads { return fetchRegimeCreditSpreads(c, deps) },
		func(c context.Context) rpc.RegimeFundingStress { return fetchRegimeFundingStress(c, deps) },
		func(c context.Context) rpc.RegimeUSDJPY { return fetchRegimeUSDJPY(c, deps) },
		func(c context.Context) rpc.RegimeGammaZero {
			if s.notServedHere(api.GammaZeroSPX.Name) {
				// The gamma read needs option chains this broker does not serve.
				deps.gaps.Add(regimeGammaInput, broker.ErrNotSupplied)
			}
			return fetchRegimeGamma(c, s)
		},
		func(c context.Context) rpc.RegimeBreadth { return fetchRegimeBreadth(c, s) },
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
	policies := s.populateStreaksWithStore(res, evaluatedStreaks)
	annotateRegimeMetadata(res, policies)
	// Cluster tallies via the shared rpc combination. The verdict needs
	// the lifecycle stage (single wording table), so it is assigned after
	// the lifecycle below.
	res.Composite = buildRegimeComposite(res)
	res.Summary = buildRegimeSummary(res)
	res.WarningDetails = append(buildRegimeWarnings(res), regimeGapWarnings(reads.Kind(), deps.gaps)...)
	res.DataQuality = regimeSnapshotDataQuality(res)
	res.SourceHealth = rpc.BuildRegimeSourceHealth(res, res.AsOf)
	res.Lifecycle = rpc.BuildRegimeLifecycle(res)
	res.Composite.Verdict = rpc.RegimeHeadline(res.Composite, res.Lifecycle.Stage)
	res.Summary.Label = res.Composite.Verdict
	res.Posture = rpc.BuildRegimePosture(res)
	res.Fingerprint = rpc.BuildRegimeFingerprint(res)
	afterPublish := func(publishContext context.Context, publication regimeSnapshotPublication) error {
		if publication.Revision > 0 {
			return s.commitRegimeSnapshotProjections(publishContext, res, evaluatedStreaks, publication)
		}
		// Revision zero is confined to legacy unit/import helpers which do not
		// own the SQLite snapshot/receipt barrier.
		var projectionErrors []error
		if s.regime.streaks != nil && evaluatedStreaks != nil {
			projectionErrors = append(projectionErrors, s.regime.streaks.CommitLegacyRegimeEvaluation(publishContext, evaluatedStreaks, publication.PublishedAt))
		}
		projectionErrors = append(projectionErrors,
			s.projectRulesRegimeStageAt(publishContext, res, publication.PublishedAt),
			s.journalRegimeDecisionPublicationContext(publishContext, res, publication),
		)
		return errors.Join(projectionErrors...)
	}
	return res, true, afterPublish, nil
}

// regimeRowPolicy is aliased to regimecore.RowPolicy in regimecore_bridge.go.

func (s *Server) populateStreaksWithStore(res *rpc.RegimeSnapshotResult, streaks *StreakStore) map[string]regimeRowPolicy {
	policies := make(map[string]regimeRowPolicy, len(streakIndicators))
	if res == nil {
		return policies
	}
	now := nyTime(res.AsOf)
	if res.AsOf.IsZero() {
		now = nyDateNow()
	}
	for _, ind := range regimecore.Indicators() {
		key := ind.Key()
		band, value := ind.BandAndValue(res)
		display := ind.DisplayBand(res)
		// Red-exit hysteresis: a red streak holds until the indicator's
		// exit threshold clears, so boundary wobble can't flap the band
		// (and reset the streak) at the entry threshold.
		held := false
		if streaks != nil && band != "" && band != "red" &&
			streaks.PrevBand(key) == "red" && ind.ExitHoldsRed(res) {
			band = "red"
			held = true
		}
		if held || (display != "" && band == "red") {
			display = "red"
		}
		fresh := ind.Fresh(res, now)
		freshnessClass := rpc.RegimeFreshnessOverdue
		if fresh {
			freshnessClass = rpc.RegimeFreshnessFresh
		}
		switch key {
		case rpc.RegimeIndicatorVIXTerm:
			freshnessClass = vixTermCadenceClass(res, now)
		case rpc.RegimeIndicatorVolOfVol:
			freshnessClass = volOfVolCadenceClass(res, now)
		case rpc.RegimeIndicatorUSDJPY:
			freshnessClass = usdJpyCadenceClass(res, now)
		case rpc.RegimeIndicatorGammaZero:
			freshnessClass = gammaCadenceClass(res, now)
		case rpc.RegimeIndicatorBreadth:
			freshnessClass = breadthCadenceClass(res, now)
		}
		// A session may only be banked from evidence that is current under the
		// indicator's own schedule. Persistence is the gate that stops one
		// reading from confirming stress, so a row measured off its cadence —
		// a mixed-vintage VIX/VIX3M ratio pre-open, a closed-venue FX tick —
		// must not spend a session toward it. Freezing here rather than in
		// bandAndValue keeps the band and its hysteresis hold on display;
		// gammaZeroStreaks has always done the same thing one layer up.
		tickBand := band
		if freshnessClass != rpc.RegimeFreshnessFresh {
			tickBand = ""
		}
		var streak *rpc.StreakInfo
		if streaks != nil {
			streak = streaks.Tick(key, value, tickBand, now)
			if band == "" {
				// Freeze the persisted counter internally, but do not attach a
				// stale prior-band streak to today's unranked row. JSON/MCP
				// consumers otherwise read "status:error" beside "streak:green",
				// which looks like usable evidence when it is only historical
				// memory.
				ind.AttachStreak(res, nil)
			} else {
				ind.AttachStreak(res, streak)
			}
		}
		freshness := &rpc.RegimeFreshness{
			Class:         freshnessClass,
			MaxAgeSeconds: rpc.RegimeSourceMaxAgeSeconds(rpc.RegimeIndicatorCluster(key)),
		}
		if key == rpc.RegimeIndicatorVolOfVol && freshnessClass == rpc.RegimeFreshnessNotDue {
			freshness.NextDueAt = volOfVolNextDue(res, now)
		}
		// A reading may change only because the measured thing changed. When
		// the row's banding inputs are absent — the market is shut, or TWS
		// has lost its link to IBKR — nothing about the market is known to
		// have moved, and recomputing from whichever partial inputs survived
		// turns a known unknown into a false reading. Measured over the
		// a fortnight, substituting daily closes for a missing
		// SPY tick would have banded yellow where the live tape read red in
		// 94 of 131 cycles, always understating credit stress. So hold the
		// last measured band instead. The row keeps its own error status, so
		// data_quality still names the lane and the outage stays visible.
		var (
			heldAt   time.Time
			bandHeld bool
		)
		if display == "" && streaks != nil {
			if prev := streaks.PrevBand(key); prev != "" {
				display, bandHeld, heldAt = prev, true, streaks.PrevBandAt(key)
			}
		}
		var elig *rpc.RegimeEligibility
		if display == "red" && !bandHeld {
			sessions := 1
			latched := false
			if streak != nil && streak.Band == "red" {
				sessions = streak.Sessions
			} else if streaks != nil {
				if prev := streaks.Get(key); prev != nil && prev.Band == "red" {
					sessions = prev.Sessions
				}
			}
			if streaks != nil {
				latched = streaks.Latched(key)
			}
			elig = rpc.EvaluateRegimeEligibility(rpc.RegimeEligibilityInput{
				Indicator:      key,
				Band:           "red",
				Depth:          ind.Depth(res),
				StreakSessions: sessions,
				Fresh:          fresh,
				FreshnessClass: freshnessClass,
				Latched:        latched,
			})
			if elig != nil && elig.Eligible && streaks != nil && band == "red" {
				streaks.Latch(key)
			}
		} else if display == "red" && streaks != nil && streaks.Latched(key) {
			// A held band never confirms, but a red that had confirmed before
			// its input went dark says so, so the lifecycle cannot read the
			// outage as a calmer market.
			elig = &rpc.RegimeEligibility{Latched: true, Reasons: []string{rpc.RegimeEligibilityInputUnavailable}}
		}
		policies[key] = regimeRowPolicy{Band: display, Eligibility: elig, Freshness: freshness, HeldAt: heldAt, Held: bandHeld, ExitHeld: held}
	}
	return policies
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
				Notes:  gammaNotes,
				Status: rpc.RegimeStatusError,
				Envelope: rpc.GammaZeroSPXResult{
					Status: rpc.GammaZeroStatusError,
					Error:  exceededMsg,
				},
			}
		}
		if !received["breadth"] {
			res.Breadth = rpc.RegimeBreadth{Notes: breadthNotes, Status: rpc.RegimeStatusError}
		}
	}

	res.AsOf = time.Now()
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
	snapshot            func(ctx context.Context, sym string, timeout time.Duration) snapshotQuote
	snapshotWith52WHigh func(ctx context.Context, sym string, timeout time.Duration) snapshotQuote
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
	officialSeries func(ctx context.Context, seriesID string) ([]regimeSeriesPoint, error)
	vvixSeries     func(ctx context.Context) ([]regimeSeriesPoint, error)
	vix3mSeries    func(ctx context.Context) ([]regimeSeriesPoint, error)
	logWarnf       func(format string, args ...any)
	// gaps collects the inputs the broker does not supply; nil in tests that
	// build their own deps.
	gaps *regimeGaps
	// now overrides the fetchers' clock reads. Tests pin it so
	// calendar-keyed behavior (the closed-date day-change pin, the
	// off-hours banding branch) is deterministic regardless of when the
	// suite runs; nil means time.Now().
	now func() time.Time
}

// regimeNow is the fetchers' clock read; see regimeDeps.now.
func regimeNow(deps *regimeDeps) time.Time {
	if deps != nil && deps.now != nil {
		return deps.now()
	}
	return time.Now()
}

// productionRegimeDeps wires the deps struct to the broker connection. Each
// input is named by symbol and kind (regimeInstrument): IBKR reads it by
// symbol as it always has, and a broker that does not supply the kind answers
// without a request, which the snapshot marks unsupplied.
func productionRegimeDeps(reads broker.Reads, sources regimeSources, logWarnf func(format string, args ...any), seriesCache *regimeSeriesCache, historyCache *regimeHistoryCache) *regimeDeps {
	officialSeries := sources.official
	vvixSeries := sources.vvix
	vix3mSeries := sources.vix3m
	if seriesCache != nil {
		officialSeries = func(ctx context.Context, seriesID string) ([]regimeSeriesPoint, error) {
			return seriesCache.Fetch(ctx, seriesID, sources.official)
		}
		if sources.vvix != nil {
			vvixSeries = func(ctx context.Context) ([]regimeSeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VVIX", func(ctx context.Context, _ string) ([]regimeSeriesPoint, error) {
					return sources.vvix(ctx)
				})
			}
		}
		if sources.vix3m != nil {
			vix3mSeries = func(ctx context.Context) ([]regimeSeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VIX3M", func(ctx context.Context, _ string) ([]regimeSeriesPoint, error) {
					return sources.vix3m(ctx)
				})
			}
		}
	}
	look := func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		return reads.BriefQuote(ctx, regimeInstrument(symbol), fields, timeout, done)
	}
	gaps := &regimeGaps{}
	noted := func(sym string, q snapshotQuote) snapshotQuote {
		gaps.Add(sym, q.refusal)
		return q
	}
	return &regimeDeps{
		snapshot: func(ctx context.Context, sym string, timeout time.Duration) snapshotQuote {
			return noted(sym, priceWithClose(briefTicks(ctx, look, sym, timeout, logWarnf)))
		},
		snapshotWith52WHigh: func(ctx context.Context, sym string, timeout time.Duration) snapshotQuote {
			return noted(sym, briefWith52WHigh(ctx, look, sym, timeout, logWarnf))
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
			gaps.Add(sym, brokerRefusal(err))
			return bars, err
		},
		settledHistory: func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
			now := time.Now()
			bars, fetched, err := regimeSettledFetch(ctx, historyCache, reads, sym, days, now)
			gaps.Add(sym, brokerRefusal(err))
			return settledBarsAt(bars, fetched, now), err
		},
		gaps:           gaps,
		officialSeries: officialSeries,
		vvixSeries:     vvixSeries,
		vix3mSeries:    vix3mSeries,
		logWarnf:       logWarnf,
	}
}

// regimeSources are the regime inputs that read no broker: the official
// series (FRED, the Federal Reserve, Treasury) and Cboe's VVIX and VIX3M
// closes.
type regimeSources struct {
	official    func(ctx context.Context, seriesID string) ([]regimeSeriesPoint, error)
	vvix, vix3m func(ctx context.Context) ([]regimeSeriesPoint, error)
}

// publicRegimeSources read the public sites; a test daemon swaps in its own
// through Server.regimeSourcesForTest so no test reaches the network.
var publicRegimeSources = regimeSources{
	official: fetchOfficialRegimeSeries,
	vvix:     fetchCBOEVVIXSeries,
	vix3m:    fetchCBOEVIX3MSeries,
}

// regimeDailyBars reads a regime input's daily bars through the broker
// connection, in the shape the regime's caches hold.
func regimeDailyBars(reads broker.Reads) func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	return func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
		if reads == nil {
			return nil, errors.New("no broker connection")
		}
		bars, err := reads.DailyBars(ctx, regimeInstrument(sym), days)
		return brokerIBKR.ToHistoricalBars(bars), err
	}
}

// regimeInstrumentKinds are the regime inputs that are not listed shares or
// funds: the volatility indices and the yen pair.
var regimeInstrumentKinds = map[string]string{
	"VIX":     "IND",
	"VIX3M":   "IND",
	"VVIX":    "IND",
	"USD.JPY": "CASH",
}

// regimeInstrument names a regime input by symbol and kind, so a broker can
// refuse a kind it does not supply rather than read another security under
// the same letters. A refused input is named in the publication.
func regimeInstrument(symbol string) broker.Instrument {
	sym := normSym(symbol)
	kind := regimeInstrumentKinds[sym]
	if kind == "" {
		kind = "STK"
	}
	return broker.Instrument{Symbol: sym, SecType: kind}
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
//     exhaustion would block past its 5s budget (the inner pollUntil never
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

func boundedSnapshot(ctx context.Context, deps *regimeDeps, sym string, budget time.Duration) snapshotQuote {
	return boundedSnapshotCall(ctx, budget, func() snapshotQuote { return deps.snapshot(ctx, sym, budget) })
}

// boundedSnapshotWith52WHigh is the boundedSnapshot wrapper for the
// snapshotWith52WHigh dep variant. Same rationale and structure.
func boundedSnapshotWith52WHigh(ctx context.Context, deps *regimeDeps, sym string, budget time.Duration) snapshotQuote {
	return boundedSnapshotCall(ctx, budget, func() snapshotQuote { return deps.snapshotWith52WHigh(ctx, sym, budget) })
}

func boundedSnapshotCall(ctx context.Context, budget time.Duration, call func() snapshotQuote) snapshotQuote {
	resCh := make(chan snapshotQuote, 1)
	go func() { resCh <- call() }()
	// Slack over budget so the dep has a chance to return its own deadline
	// error before we bail. The slack matters when the inner code DOES
	// honour ctx — without it, we'd race the inner deadline and lose,
	// returning zeros instead of the inner path's classified result.
	select {
	case got := <-resCh:
		return got
	case <-time.After(budget + boundedSnapshotSlack):
		return snapshotQuote{}
	case <-ctx.Done():
		return snapshotQuote{}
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
// own regimeHistoryCache entry, so closed-date reads cost at most one
// HMDS call per symbol per cache freshness window.
const regimeTapePinLookbackDays = 15

// regimePrevSessionDates returns the last n completed US-equity trading
// session dates strictly before now's market-local date, newest first,
// as YYYY-MM-DD strings. Same day-by-day walkback as
// previousMarketCloseTime (handlers.go); 21 calendar days of slack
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
		switch historyBarSessionDate(bar) {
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

// regimeRoleNote is the role sentence a co-sign row carries beside its own
// confirmation gate. It reads the one role list (rpc.RegimeIndicatorRole).
func regimeRoleNote(indicator string) string {
	if rpc.RegimeIndicatorRole(indicator) != rpc.RegimeRoleCoSign {
		return ""
	}
	witnesses := rpc.RegimeWitnessNames()
	return " This row is a co-sign: an eligible red counts toward confirmed stress only while a stress witness stands (" +
		strings.Join(witnesses[:len(witnesses)-1], ", ") + ", or " + witnesses[len(witnesses)-1] + "), and by itself it opens no warning."
}

const vixTermNotes = "VIX (30-day implied vol) divided by VIX3M (3-month implied vol). Spec thresholds: <0.92 green (healthy contango), 0.92-1.00 yellow (flattening), >1.00 red (backwardation — acute stress pricing). Signal requires sustained inversion over 2-3 sessions, not a single Fed-day spike. Confirmation gate: a red may confirm stress only after 2 consecutive NY trading sessions of inversion (or ratio >= 1.05 day one) on a fresh same-session tick; earlier or stale reds are provisional and warn only. In session VIX3M comes from the gateway; outside Cboe's publication window the served VIX3M is Cboe's official dated close, and comparing it against the gateway's own reading (vix3m_cross_check) is what makes a stuck or lapsed index subscription visible — an uncorroborated or contradicted leg reads overdue, never not_due. On official non-trading dates the VIX day-change fields are pinned to the official daily closes of the last two completed sessions (vix_change_basis names them); frozen weekend prints and reset prev-close anchors never serve as day-change inputs."

// officialVIX3MClose is Cboe's latest published VIX3M daily close. problem
// carries why there is none, for the caller to log — this value crosses a
// goroutine boundary, and every other regimeDeps callback is invoked from the
// fetcher's own goroutine.
type officialVIX3MClose struct {
	value   float64
	date    time.Time
	ok      bool
	problem string
}

// fetchOfficialVIX3MClose reads Cboe's published VIX3M series. Failure is not
// an error for the caller: the row still has the gateway leg, and the missing
// corroboration is reported through the cross-check verdict instead.
func fetchOfficialVIX3MClose(ctx context.Context, deps *regimeDeps) officialVIX3MClose {
	if deps == nil || deps.vix3mSeries == nil {
		return officialVIX3MClose{problem: "no Cboe official VIX3M series fetcher configured"}
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	points, err := deps.vix3mSeries(cctx)
	if err != nil {
		return officialVIX3MClose{problem: "Cboe official VIX3M close unavailable: " + err.Error()}
	}
	latest, ok := latestSeriesPoint(points)
	if !ok || latest.Value <= 0 {
		return officialVIX3MClose{problem: "Cboe official VIX3M file carried no usable observation"}
	}
	return officialVIX3MClose{value: latest.Value, date: latest.Date, ok: true}
}

// resolveVIX3MOffWindow settles the served VIX3M leg once dissemination has
// stopped, and records what the two independent sources establish about it.
//
// The broker keeps answering off-window whatever the value's real age: in
// frozen mode it re-sends its last known print on request, and an index carries
// no trade timestamp to date it with. So a lapsed entitlement or a stale
// contract id looks exactly like a healthy quiet market. Cboe's close is dated,
// which makes it both the better leg and the only way to catch a broker leg
// that has stopped tracking the index.
//
// Cboe publishes after the session, so between the close and publication the
// official file still holds the previous session. There the broker leg stands
// in — bounded to exactly one session, since a file more than one session
// behind is a lapsed source, not a slow one.
//
// The row's status is deliberately untouched here: an official close is
// end-of-day evidence and must never reach the confirmable freshness a live
// same-session tick earns. The caller lands every off-window row on stale.
func resolveVIX3MOffWindow(row *rpc.RegimeVIXTerm, official officialVIX3MClose, now time.Time) {
	if row == nil {
		return
	}
	lastStart, lastEnd, ok := vix3mLastDisseminationWindow(now)
	if !ok {
		// Outside embedded calendar coverage there is no window to date a
		// close against; the cadence classifier already reads overdue.
		return
	}
	if official.ok {
		row.VIX3MOfficial = new(official.value)
		row.VIX3MOfficialDate = official.date.Format("2006-01-02")
	}
	lastSession := lastStart.Format("2006-01-02")
	switch {
	case official.ok && row.VIX3MOfficialDate == lastSession:
		gateway := row.VIX3M
		row.VIX3MGatewayLast = gateway
		row.VIX3M = new(official.value)
		row.VIX3MSource = rpc.VIX3MSourceOfficial
		row.VIX3MQuality = &rpc.Quality{
			AsOf:           lastEnd,
			FreshnessClass: rpc.FreshnessDerived,
			Confidence:     rpc.ConfidenceFirm,
			Source:         "Cboe official VIX3M close " + lastSession,
		}
		switch {
		case gateway == nil:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckOfficialOnly
		case math.Abs(*gateway-official.value) <= vix3mCrossSourceTolerance:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckAgree
		default:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckDisagree
		}
	case official.ok && row.VIX3MOfficialDate == previousVIX3MSessionDate(lastStart):
		row.VIX3MCrossCheck = rpc.VIX3MCrossCheckPendingPublication
	default:
		row.VIX3MCrossCheck = rpc.VIX3MCrossCheckUnverified
	}
}

// previousVIX3MSessionDate is the session one publication window before the one
// starting at lastStart. Reading the calendar a second before that start makes
// the session before it the "last completed" one.
func previousVIX3MSessionDate(lastStart time.Time) string {
	start, _, ok := vix3mLastDisseminationWindow(lastStart.Add(-time.Second))
	if !ok {
		return ""
	}
	return start.Format("2006-01-02")
}

// carryVIXTermFromLastGood repairs a VIX term row that lost only its VIX3M leg
// to a fetch timeout. Blanking the row over one missed poll of a thin index
// costs the whole vol cluster, and the missed poll says nothing about the live
// VIX leg beside it.
//
// Two bounds, one per side of the publication window. Outside it VIX3M cannot
// have changed, so the previous print is still the newest value that exists,
// bounded to the most recently completed window — anything older is a dead
// subscription rather than a slow one. Inside it a missed poll is a failed
// refresh, so the carry holds only while the print is from this window and
// still inside the agreed tolerance, and the row is stale, not not_due: it
// bands and stays visible but can never confirm.
//
// Off-window this is the third tier, reached only when Cboe has not published
// the last completed window either — exactly the evening gap the official close
// cannot cover. A carried leg is still uncorroborated, so it keeps whatever
// cross-check verdict this snapshot's official evidence produced.
func carryVIXTermFromLastGood(res, prev *rpc.RegimeSnapshotResult, now time.Time) bool {
	if res == nil || prev == nil {
		return false
	}
	row := &res.VIXTermStructure
	if row.Status != rpc.RegimeStatusError || row.VIX == nil || row.VIX3M != nil {
		return false
	}
	carried := prev.VIXTermStructure
	if carried.VIX3M == nil || *carried.VIX3M <= 0 || carried.VIX3MQuality == nil {
		return false
	}
	if vix3mDisseminating(nyTime(now)) {
		candidate := *row
		candidate.VIX3M = carried.VIX3M
		candidate.VIX3MQuality = carried.VIX3MQuality
		candidate.VIX3MAnchorVIX = carried.VIX3MAnchorVIX
		if !vix3mCarryWithinTolerance(candidate, nyTime(now)) {
			return false
		}
	} else {
		start, _, ok := vix3mLastDisseminationWindow(now)
		if !ok || carried.VIX3MQuality.AsOf.Before(start) {
			return false
		}
	}
	quality := *carried.VIX3MQuality
	quality.Source += " · carried, no tick within budget"
	ratio := *row.VIX / *carried.VIX3M
	row.VIX3M = carried.VIX3M
	row.VIX3MQuality = &quality
	row.VIX3MSource = rpc.VIX3MSourceGateway
	row.VIX3MAnchorVIX = carried.VIX3MAnchorVIX
	row.Ratio = &ratio
	row.DataType = rpc.MarketDataFrozen
	row.Status = rpc.RegimeStatusStale
	row.ErrorMessage = ""
	return true
}

func fetchRegimeVIXTerm(ctx context.Context, deps *regimeDeps) rpc.RegimeVIXTerm {
	out := rpc.RegimeVIXTerm{Notes: vixTermNotes}
	now := regimeNow(deps)

	// Cboe publishes closes, so its file only settles the leg once dissemination
	// has stopped; fetching it in session would be pure traffic and would log an
	// unreachable source nothing was going to read. One evaluation of the window
	// drives both the fetch and the resolution, so a snapshot spanning the
	// boundary cannot decide the two halves differently. The read is plain HTTP
	// with no bearing on the gateway legs, so it runs alongside them rather than
	// after: serialising it would add its budget to a row that already spends 13s.
	// The goroutine touches no other dep and does not log — a background failure
	// is reported once, by this fetcher, after the join.
	offWindow := !vix3mDisseminating(nyTime(now))
	officialCh := make(chan officialVIX3MClose, 1)
	if offWindow {
		go func() { officialCh <- fetchOfficialVIX3MClose(ctx, deps) }()
	}

	// VIX itself usually delivers a live mark (tick 37) even off-hours.
	// VIX3M is a thinner CBOE index whose calculation only updates with
	// active SPX option flow; pre-open it routinely emits no live ticks
	// at all and the snapshot helper falls back to the previous
	// regular-session close (tick 9) so the ratio still ranks. The
	// data-type field then reports "prev_close", whatever the feed, so
	// the row is ranked and shown as an old value, never as a live one.
	vixQ := boundedSnapshot(ctx, deps, "VIX", 5*time.Second)
	// VIX day-change anchor. Trading dates: populate as soon as tick 9
	// lands alongside a live print — independent of whether VIX3M
	// arrives, and ahead of the no-tick early return, so the dashboard
	// header stays useful when the ratio leg fails. Closed dates: pin to
	// official closes (see the closed-date pinning block above) — the
	// frozen print and the tick-9 anchor may each have reset
	// independently since the last session.
	if state, reason, _ := rpc.TapeSessionFor(now); state == rpc.TapeSessionClosedDate {
		if pin, ok := regimeClosedDateTapePin(ctx, deps, "VIX", now, reason); ok {
			out.VIXPrevClose = new(pin.prev)
			chg := (pin.last - pin.prev) / pin.prev * 100
			out.VIXChangePct = &chg
			out.VIXChangeBasis = pin.basis
		} else {
			out.FieldsMissing = append(out.FieldsMissing, "vix_day_change")
		}
	} else if vixQ.dataType == rpc.MarketDataPrevClose {
		// The price is the anchor itself: there is no change to state.
		out.FieldsMissing = append(out.FieldsMissing, "vix_day_change")
	} else if vixQ.price > 0 && vixQ.prevClose > 0 {
		out.VIXPrevClose = new(vixQ.prevClose)
		chg := (vixQ.price - vixQ.prevClose) / vixQ.prevClose * 100
		out.VIXChangePct = &chg
	}
	if vixQ.price <= 0 {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VIX: no spot tick"
		return out
	}
	// 8 s budget (vs 5 s for VIX) because VIX3M is a much thinner
	// CBOE index: off-hours the gateway sometimes takes longer than
	// the VIX leg to push the close tick, and 5 s reliably lost it on
	// cold-frozen-mode calls even with a warm contract cache. 8 s
	// matches the SPY 52w-high budget for the same reason.
	vix3mQ := boundedSnapshot(ctx, deps, "VIX3M", 8*time.Second)
	if vix3mQ.price > 0 {
		out.VIX3M = new(vix3mQ.price)
		out.VIX3MQuality = vix3mTickQuality(vix3mQ.observedAt, regimeNow(deps), vix3mQ.dataType)
		out.VIX3MSource = rpc.VIX3MSourceGateway
	}
	if offWindow {
		official := <-officialCh
		if official.problem != "" {
			warnDeps(deps, "regime: %s", official.problem)
		}
		resolveVIX3MOffWindow(&out, official, now)
	}

	out.VIX = new(vixQ.price)
	out.VIXQuality = firmTickQuality(vixQ.observedAt, regimeNow(deps), vixQ.dataType, "VIX tick")
	if out.VIX3M == nil {
		// One arm of the pair is enough to be informative, but the
		// ratio cannot be computed; surface VIX alone with an
		// error_message so the consumer knows the ratio is missing.
		out.DataType = vixQ.dataType
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VIX3M: no tick within budget (thin CBOE index, common off-hours)"
		if offWindow {
			out.ErrorMessage += " and no Cboe official close for the last completed session"
		}
		return out
	}
	// Anchor the pair only when both legs are live gateway observations: a
	// frozen leg, or an official close standing in for one, was observed when
	// this VIX print did not exist, so it anchors nothing.
	if out.VIX3MSource == rpc.VIX3MSourceGateway &&
		rpc.IsLiveDataType(vix3mQ.dataType) && rpc.IsLiveDataType(vixQ.dataType) {
		out.VIX3MAnchorVIX = new(vixQ.price)
	}

	r := vixQ.price / *out.VIX3M
	out.Ratio = &r
	if out.VIX3MSource == rpc.VIX3MSourceOfficial {
		// An end-of-day close is frozen evidence by construction, whatever
		// mode the gateway happened to report for its own leg.
		out.DataType = rpc.MarketDataFrozen
		out.Status = rpc.RegimeStatusStale
		return out
	}
	// The ratio is only as fresh as the staler leg. Both must be live
	// to call the whole row "live".
	out.DataType = vixQ.dataType
	if !rpc.IsLiveDataType(vix3mQ.dataType) {
		out.DataType = vix3mQ.dataType
	}
	if rpc.IsLiveDataType(out.DataType) {
		out.Status = rpc.RegimeStatusOK
	} else {
		out.Status = rpc.RegimeStatusStale
	}
	return out
}

const volOfVolNotes = "VVIX (Cboe VIX-of-VIX) from Cboe's official daily VVIX time series. Bands (vvix_daily_v3): green below 90, or at 90-120 without upward motion; yellow when at or above 90 AND risen at least 3% over the last 5 sessions (amber is a transition, not a resting zone — VVIX's structural floor sits near 85-90, and the v1 static band was amber on 47% of calm days in a 10-year replay); red at or above 120 regardless of trend, held until a close below 115. A missing 5-session change holds yellow at level rather than softening the warning. This is an evidence-balance input, not a volatility forecast; use with VIX term structure because both live in the equity-vol cluster and can disagree. Confirmation gate: a red is at 120 or more on its first session, the gate's day-one depth, so it is eligible at once on a current official close; a red held between 115 and 120 keeps that eligibility."

func fetchRegimeVolOfVol(ctx context.Context, deps *regimeDeps) rpc.RegimeVolOfVol {
	out := rpc.RegimeVolOfVol{
		Symbol: "VVIX",
		Notes:  volOfVolNotes,
		Source: "Cboe official VVIX daily time series",
	}
	if deps == nil || deps.vvixSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "VVIX: no official series fetcher configured"
		return out
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	points, err := deps.vvixSeries(cctx)
	cancel()
	if err != nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VVIX: " + err.Error()
		return out
	}
	latest, ok := latestSeriesPoint(points)
	if !ok || latest.Value <= 0 {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VVIX: no usable observation"
		return out
	}
	out.Last = new(latest.Value)
	out.AsOfDate = latest.Date.Format("2006-01-02")
	out.ValueQuality = officialDailyQuality(latest.Date, "Cboe VVIX daily close")
	if lagged, ok := laggedSeriesPoint(points, 20); ok && lagged.Value > 0 {
		chg := (latest.Value - lagged.Value) / lagged.Value * 100
		out.Change20D = &chg
	}
	if lagged, ok := laggedSeriesPoint(points, 5); ok && lagged.Value > 0 {
		chg := (latest.Value - lagged.Value) / lagged.Value * 100
		out.Change5D = &chg
	}
	out.Range52W = range52WFromSeries(points, latest.Value, time.Now())
	out.Status = statusForOfficialDaily(latest.Date, time.Now())
	return out
}

var hygSpyNotes = "HYG (high-yield corporate bond ETF) vs SPY context. Spec thresholds: green when HYG is above its 50-day SMA; yellow when HYG breaks below its 50-day SMA; red when HYG is below its 50-day SMA while SPY remains within 3% of its 52-week high. Use the row's streak.sessions to distinguish an early one-session divergence from a sustained 5+ session credit downtrend. Observation window 2-4 weeks; single-day moves are noise. Confirmation gate: a red is eligible only when HYG is at least 0.25% below the 50DMA for 2 sessions (or 1.0% below day one); the band is judged on settled daily closes only: HYG's latest settled close (hyg_close) against the mean of the 50 settled closes to it, and SPY's close of the same session (spy_close) against its highest high over the 252 settled sessions to it (spy_close_52w_high); a bar of a session not yet settled is never read, by the regime gate's own rule. hyg_price, spy_price and spy_52w_high are the live quotes, shown and never banded. When the live HYG spot is unavailable the row is marked stale. On official non-trading dates the SPY day-change fields are pinned to the official daily closes of the last two completed sessions (spy_change_basis names them), so a closed-date header shows the last completed session's true change, never a drifted weekend anchor. Exit rule: once red, the row stays red until HYG closes at or above its 50-day average, even after SPY falls more than 3% from its high (red_held says so; streak.since is the session the red began). The 50-day average and the close are the mandate regime gate's credit reading's, on the same settled bars; the gate reads above only when strictly above and flips only after two closes agree, so its since date can trail hyg_50dma_run.since by a session." + regimeRoleNote(rpc.RegimeIndicatorHYGSPY)

// HYGLookbackDays is the calendar-day window passed to the HMDS
// history fetch. The 50-day SMA needs only the newest 50 bars; the
// window is a full year so the same fetch also anchors the 52-week
// range context. Exactly 365: formatHistoricalDuration maps anything
// larger to a years-unit request ("2 Y"), a heavier HMDS shape than
// the "365 D" the SPY 52w-high fallback already relies on. Widened
// from 90 in the range-context change.
const HYGLookbackDays = 365

func fetchRegimeHYGSPY(ctx context.Context, deps *regimeDeps) rpc.RegimeHYGSPYDivergence {
	out := rpc.RegimeHYGSPYDivergence{Notes: hygSpyNotes}
	now := regimeNow(deps)

	hygQ := boundedSnapshot(ctx, deps, "HYG", 5*time.Second)
	hyg := hygQ.price
	hygSpotMissing := hyg <= 0
	if !hygSpotMissing {
		out.HYGPrice = new(hyg)
		out.HYGDataType = hygQ.dataType
		out.HYGQuality = firmTickQuality(hygQ.observedAt, regimeNow(deps), hygQ.dataType, "HYG tick (ARCA)")
	}

	// SPY: pull spot + 52-week high in one combined subscribe so tick
	// 165 (Misc Stats) has time to land. Either field may still come
	// back zero — the predicate inside snapshotWith52WHigh returns
	// partial results on timeout so a cold-start gateway still
	// surfaces what it had. 8s budget (vs 5s for plain snapshots)
	// because the Misc-Stats tick reliably arrives later than the
	// price triple in observed traces.
	spyQ := boundedSnapshotWith52WHigh(ctx, deps, "SPY", 8*time.Second)
	spy, spyPrev, spy52 := spyQ.price, spyQ.prevClose, spyQ.week52High
	if spy > 0 {
		out.SPYPrice = new(spy)
		out.SPYQuality = firmTickQuality(spyQ.observedAt, regimeNow(deps), spyQ.dataType, "SPY tick")
	}
	// SPY day-change anchor. Trading dates: the same tick-9 close the
	// subscribe captures alongside the price triple, so the dashboard
	// header carries "SPY 530.42 +1.20 (+0.23%)" without a separate
	// quote call. Closed dates: pin to official closes (see the
	// closed-date pinning block above) — a closed-date header once showed
	// SPY +0.00% beside VIX +12.19% after the SPY anchor rolled forward
	// alone.
	if state, reason, _ := rpc.TapeSessionFor(now); state == rpc.TapeSessionClosedDate {
		if pin, ok := regimeClosedDateTapePin(ctx, deps, "SPY", now, reason); ok {
			out.SPYPrevClose = new(pin.prev)
			diff := pin.last - pin.prev
			out.SPYChange = &diff
			pct := diff / pin.prev * 100
			out.SPYChangePct = &pct
			out.SPYChangeBasis = pin.basis
		} else {
			out.FieldsMissing = append(out.FieldsMissing, "spy_day_change")
		}
	} else if spyQ.dataType == rpc.MarketDataPrevClose {
		// The price is the anchor itself: there is no change to state.
		out.FieldsMissing = append(out.FieldsMissing, "spy_day_change")
	} else if spy > 0 && spyPrev > 0 {
		out.SPYPrevClose = new(spyPrev)
		diff := spy - spyPrev
		out.SPYChange = &diff
		pct := diff / spyPrev * 100
		out.SPYChangePct = &pct
	}
	// SPY's settled daily bars: the red condition's close and 52-week high,
	// and the 52-week high's fallback when tick 165 is absent. Request 400
	// calendar days (broker duration 2 Y) to cover 252 observations.
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	spyBars, spyErr := regimeSettledHistory(sctx, deps, "SPY", 400)
	scancel()
	if spy52 > 0 {
		out.SPY52WHigh = new(spy52)
		out.SPY52WHighQuality = firmTickQuality(spyQ.observedAt, regimeNow(deps), spyQ.dataType, "SPY tick 165 (Misc Stats)")
	} else {
		// Frozen-mode fallback: in MarketDataType=2 the gateway sends
		// the price triple as one static snapshot then goes silent —
		// tick 165 (Misc Stats) never arrives, no matter the budget.
		// Take max(High) over the newest 252 settled daily bars fetched
		// above instead, so the indicator stays 3-state at all hours.
		// The live tick stays primary; this branch runs only when the
		// gateway supplied no value.
		switch {
		case spyErr != nil:
			warnDeps(deps, "regime: SPY 52w high history fetch failed: %v", spyErr)
		case len(spyBars) < 252:
			warnDeps(deps, "regime: SPY 52w high insufficient bars: got %d, want ~252", len(spyBars))
		default:
			hi := maxHigh(spyBars, 252)
			if hi > 0 {
				out.SPY52WHigh = new(hi)
				out.SPY52WHighQuality = derivedQuality(historyBarAsOf(spyBars[len(spyBars)-1], time.Time{}), "SPY 252-session max(High) fallback")
				if !regimeHistoryCurrent(spyBars, now) {
					out.FieldsMissing = append(out.FieldsMissing, "spy_history_stale")
				}
			}
		}
	}

	// 50-day SMA on HYG. HYGLookbackDays explains the calendar-day
	// window it is drawn from.
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := regimeSettledHistory(hctx, deps, "HYG", HYGLookbackDays)
	hcancel()
	switch {
	case err != nil:
		warnDeps(deps, "regime: HYG 50DMA history fetch failed: %v", err)
	case len(bars) < 50:
		warnDeps(deps, "regime: HYG 50DMA insufficient bars: got %d, need 50", len(bars))
	default:
		sma := averageClose(bars, 50)
		if sma > 0 {
			out.HYG50DMA = new(sma)
			out.HYG50DMAQuality = derivedQuality(historyBarAsOf(bars[len(bars)-1], now), "HYG 50-bar SMA")
			out.HYG50DMARun = averageRun(bars, 50)
		}
	}

	// Outside the regular US equity session the served HYG price is the
	// latest official daily close, never a thin pre/post-market print —
	// a thin print once classified a credit red off a 7 bps
	// pre-open wobble. The settled close is the newest cadence-fresh
	// observation off-hours, so a row with a spot tick stays status ok.
	// The close also keeps the row bandable when the spot tick is missing
	// at any hour; that degraded path is marked stale below. The band
	// itself reads only the settled closes below, never this price. SPY
	// keeps its tick: on trading dates the SPY day-change tape fields must
	// keep reflecting the live tape (closed dates pin those fields to
	// official closes above).
	if (out.HYGPrice == nil || !usEquityRTHOpen(now)) && len(bars) > 0 {
		if c := bars[len(bars)-1].Close; c > 0 {
			out.HYGPrice = new(c)
			out.HYGDataType = "close"
			qualityLabel := "HYG latest official daily close (off-hours banding input)"
			if hygSpotMissing {
				qualityLabel = "HYG latest official daily close (spot-miss banding input)"
				out.FieldsMissing = append(out.FieldsMissing, "hyg_spot_tick")
				// Off-RTH a subscribe delivering no tick is the expected thin
				// tape, recorded in FieldsMissing/quality; warning is reserved
				// for the RTH case, where a dead HYG spot is a real feed fault.
				if usEquityRTHOpen(now) {
					warnDeps(deps, "regime: HYG spot subscribe delivered no tick; latest official close is serving as banding input")
				}
			}
			out.HYGQuality = derivedQuality(historyBarAsOf(bars[len(bars)-1], now), qualityLabel)
		}
	}

	// The band is judged on settled closes only: HYG's latest settled close
	// against the average of the 50 settled closes to it, and SPY's close of
	// the same session against its 252-session high. The live quotes above are shown,
	// never banded.
	if len(bars) > 0 && bars[len(bars)-1].Close > 0 {
		last := bars[len(bars)-1]
		out.HYGClose, out.CloseSession = new(last.Close), historyBarSessionDate(last)
		if out.HYG50DMA != nil {
			pct := (last.Close - *out.HYG50DMA) / *out.HYG50DMA * 100
			out.HYGVs50DMAPct = &pct
		}
		out.HYGRange52W = range52WFromBars(bars, last.Close, now)
		// The range folds the close into its low, so a close at or under the
		// year's lowest close lands exactly on 0.
		out.HYGAt52WLow = out.HYGRange52W != nil && out.HYGRange52W.Pos == 0
	}
	if spyErr == nil && len(spyBars) >= 252 && out.CloseSession != "" {
		last := spyBars[len(spyBars)-1]
		if historyBarSessionDate(last) == out.CloseSession && last.Close > 0 {
			out.SPYClose = new(last.Close)
			if hi := maxHigh(spyBars, 252); hi > 0 {
				out.SPYClose52WHigh = new(hi)
			}
		}
	}
	if out.HYG50DMA != nil && !regimeHistoryCurrent(spyBars, now) && !slices.Contains(out.FieldsMissing, "spy_history_stale") {
		out.FieldsMissing = append(out.FieldsMissing, "spy_history_stale")
	}

	if out.HYGPrice == nil || out.SPYPrice == nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "HYG or SPY spot missing"
		return out
	}
	out.Status = rpc.RegimeStatusOK
	if hygSpotMissing || (out.HYGDataType != "close" && !rpc.IsLiveDataType(hygQ.dataType)) {
		out.Status = rpc.RegimeStatusStale
	}
	if spyQ.dataType == rpc.MarketDataPrevClose {
		out.Status = rpc.RegimeStatusStale
	}
	if out.HYG50DMA != nil && !regimeHistoryCurrent(bars, now) {
		out.Status = rpc.RegimeStatusStale
		out.FieldsMissing = append(out.FieldsMissing, "hyg_history_stale")
	}
	for _, missing := range out.FieldsMissing {
		if missing == "spy_history_stale" {
			out.Status = rpc.RegimeStatusStale
		}
	}
	// Advisory sub-field annotations — the row's primary measurements
	// landed, but a renderer may want to dim "52w-high" or "50DMA"
	// cells that didn't.
	if out.SPY52WHigh == nil {
		out.FieldsMissing = append(out.FieldsMissing, "spy_52w_high")
	}
	if out.HYG50DMA == nil {
		out.FieldsMissing = append(out.FieldsMissing, "hyg_50dma")
	}
	return out
}

const (
	fredSeriesHYOAS = "BAMLH0A0HYM2"
	fredSeriesIGOAS = "BAMLC0A0CM"
)

var regimeOfficialSeriesBudget = 12 * time.Second
var regimeTreasurySeriesBudget = 30 * time.Second

const creditSpreadsNotes = "Cash credit spreads from official ICE BofA OAS series via FRED/St. Louis Fed: high-yield OAS (BAMLH0A0HYM2) and investment-grade corporate OAS (BAMLC0A0CM). Units are percentage points. Default heuristic bands use HY OAS: <4.0 green, 4.0-5.5 yellow, >5.5 red; a 20-observation HY OAS widening of >0.50 pp is mixed and >1.00 pp is stressed. This complements HYG/SPY: HYG is faster intraday, OAS is the official cash-credit close. Confirmation gate: the red levels are already deep, so a fresh red confirms after 1 session. This row is a stress witness: a current row opens an early warning by itself from its yellow widening step, before it is red; a yellow from the level alone does not."

func fetchRegimeCreditSpreads(ctx context.Context, deps *regimeDeps) rpc.RegimeCreditSpreads {
	out := rpc.RegimeCreditSpreads{
		Notes:  creditSpreadsNotes,
		Source: "FRED/St. Louis Fed official ICE BofA OAS series",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "credit spreads: no official series fetcher configured"
		return out
	}
	hyPoints, hyErr, igPoints, igErr := fetchRegimeSeriesPair(ctx, deps, fredSeriesHYOAS, fredSeriesIGOAS, regimeOfficialSeriesBudget, regimeOfficialSeriesBudget)
	if hyErr != nil || igErr != nil {
		out.Status = rpc.RegimeStatusError
		switch {
		case hyErr != nil && igErr != nil:
			out.ErrorMessage = "HY OAS: " + hyErr.Error() + "; IG OAS: " + igErr.Error()
		case hyErr != nil:
			out.ErrorMessage = "HY OAS: " + hyErr.Error()
		default:
			out.ErrorMessage = "IG OAS: " + igErr.Error()
		}
		return out
	}
	now := time.Now()
	hy, hyOK := latestSeriesPoint(hyPoints)
	ig, igOK := latestSeriesPoint(igPoints)
	if !hyOK {
		out.FieldsMissing = append(out.FieldsMissing, "hy_oas")
	}
	if !igOK {
		out.FieldsMissing = append(out.FieldsMissing, "ig_oas")
	}
	if !hyOK && !igOK {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "credit spreads: no usable FRED observations"
		return out
	}
	if hyOK {
		out.HYOAS = new(hy.Value)
		out.HYOASQuality = officialDailyQuality(hy.Date, "FRED "+fredSeriesHYOAS+" HY OAS")
		out.AsOfDate = hy.Date.Format("2006-01-02")
		if lagged, ok := laggedSeriesPoint(hyPoints, 20); ok {
			chg := hy.Value - lagged.Value
			out.HY20DChange = &chg
		}
	}
	if igOK {
		out.IGOAS = new(ig.Value)
		out.IGOASQuality = officialDailyQuality(ig.Date, "FRED "+fredSeriesIGOAS+" IG OAS")
		if out.AsOfDate == "" || ig.Date.Before(hy.Date) {
			out.AsOfDate = ig.Date.Format("2006-01-02")
		}
	}
	if hyOK && igOK {
		spread := hy.Value - ig.Value
		out.HYIGSpread = &spread
		out.SpreadQuality = officialDerivedQuality(minTime(hy.Date, ig.Date), "HY OAS minus IG OAS")
	}
	if hyOK && igOK && hy.Date.Format("2006-01-02") != ig.Date.Format("2006-01-02") {
		out.FieldsMissing = append(out.FieldsMissing, "series_date_mismatch")
	}
	if out.HYOAS == nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "credit spreads: HY OAS missing; cannot band"
		return out
	}
	out.Status = statusForOfficialDaily(hy.Date, now)
	return out
}

func fetchRegimeSeriesPair(ctx context.Context, deps *regimeDeps, leftID, rightID string, leftBudget, rightBudget time.Duration) ([]regimeSeriesPoint, error, []regimeSeriesPoint, error) {
	type result struct {
		id     string
		points []regimeSeriesPoint
		err    error
	}
	ch := make(chan result, 2)
	fetchOne := func(seriesID string, budget time.Duration) {
		cctx, cancel := context.WithTimeout(ctx, budget)
		points, err := deps.officialSeries(cctx, seriesID)
		cancel()
		ch <- result{id: seriesID, points: points, err: err}
	}
	go fetchOne(leftID, leftBudget)
	go fetchOne(rightID, rightBudget)

	var leftPoints, rightPoints []regimeSeriesPoint
	var leftErr, rightErr error
	for range 2 {
		select {
		case got := <-ch:
			if got.id == leftID {
				leftPoints, leftErr = got.points, got.err
			} else {
				rightPoints, rightErr = got.points, got.err
			}
		case <-ctx.Done():
			if leftErr == nil && leftPoints == nil {
				leftErr = ctx.Err()
			}
			if rightErr == nil && rightPoints == nil {
				rightErr = ctx.Err()
			}
			return leftPoints, leftErr, rightPoints, rightErr
		}
	}
	return leftPoints, leftErr, rightPoints, rightErr
}

const (
	fredSeriesCP3M    = "RIFSPPFAAD90NB"
	fredSeriesTBill3M = "DTB3"
)

const fundingStressNotes = "Funding stress proxy from the OFR FSI source set: 90-day AA financial commercial paper rate minus 13-week Treasury bill bank-discount rate. The commercial-paper leg comes from the Federal Reserve Commercial Paper Data Download Program; the bill leg comes from U.S. Treasury Daily Treasury Bill Rates. Units are basis points. Bands (funding_cp_tbill_v2): green below 25 bp, or at 25-75 bp without a rise; yellow when at or above 25 bp AND up at least 10 bp over the last five CP publications (amber is a transition, not a resting zone — the calm-level range spans rate regimes, and the v1 static band was amber on 26.6% of calm days in an 11-year replay); red at or above 75 bp regardless of trend. A missing five-publication change holds yellow at level rather than softening the warning. This is a slow daily funding/liquidity check that confirms rather than leads equity-driven stress. Confirmation gate: the 75 bp red level is the depth gate; a fresh red confirms after 1 session."

func fetchRegimeFundingStress(ctx context.Context, deps *regimeDeps) rpc.RegimeFundingStress {
	out := rpc.RegimeFundingStress{
		Notes:  fundingStressNotes,
		Source: "Federal Reserve Commercial Paper DDP + U.S. Treasury Daily Treasury Bill Rates",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "funding stress: no official funding series fetcher configured"
		return out
	}
	cpPoints, cpErr, tbPoints, tbErr := fetchRegimeSeriesPair(ctx, deps, fredSeriesCP3M, fredSeriesTBill3M, regimeOfficialSeriesBudget, regimeTreasurySeriesBudget)
	if cpErr != nil || tbErr != nil {
		out.Status = rpc.RegimeStatusError
		switch {
		case cpErr != nil && tbErr != nil:
			out.ErrorMessage = "CP 3M: " + cpErr.Error() + "; T-bill 3M: " + tbErr.Error()
		case cpErr != nil:
			out.ErrorMessage = "CP 3M: " + cpErr.Error()
		default:
			out.ErrorMessage = "T-bill 3M: " + tbErr.Error()
		}
		return out
	}
	now := regimeNow(deps)
	cp, cpOK := latestSeriesPoint(cpPoints)
	tb, tbOK := latestSeriesPointAtOrBefore(tbPoints, cp.Date, 3)
	if !cpOK {
		out.FieldsMissing = append(out.FieldsMissing, "cp_3m_rate")
	}
	if !tbOK {
		out.FieldsMissing = append(out.FieldsMissing, "tbill_3m_rate")
	}
	if !cpOK || !tbOK {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "funding stress: CP or T-bill observation missing; cannot compute spread"
		return out
	}
	out.CP3M = new(cp.Value)
	out.TBill3M = new(tb.Value)
	spread := (cp.Value - tb.Value) * 100
	out.SpreadBps = &spread
	// Spread five CP publications back, on the sparse leg's own dates with
	// the newest bill print at or before each one — the same join the
	// funding_cp_tbill_v2 calibration replay used.
	if cp5, ok := laggedSeriesPoint(cpPoints, 5); ok {
		if bill5, ok := latestSeriesPointAtOrBefore(tbPoints, cp5.Date, 3); ok {
			prior := (cp5.Value - bill5.Value) * 100
			rise := spread - prior
			out.Change5Bps = &rise
		}
	}
	asOf := minTime(cp.Date, tb.Date)
	out.AsOfDate = asOf.Format("2006-01-02")
	out.CP3MQuality = officialDailyQuality(cp.Date, "Federal Reserve Commercial Paper DDP RIFSPPFAAD90_N.B")
	out.TBill3MQuality = officialDailyQuality(tb.Date, "U.S. Treasury Daily Treasury Bill Rates 13-week bank discount")
	out.SpreadQuality = officialDerivedQuality(asOf, "90-day AA financial CP minus 13-week Treasury bill")
	if cp.Date.Format("2006-01-02") != tb.Date.Format("2006-01-02") {
		out.FieldsMissing = append(out.FieldsMissing, "series_date_mismatch")
	}
	out.Status = statusForOfficialDaily(asOf, now)
	return out
}

var usdJpyNotes = "USD/JPY exchange rate. Spec thresholds: stable or <1% weekly move (green); 1-2% weekly yen strength i.e. USD/JPY falling (yellow); >2% in 3 days or >3% in a week (red). Speed of move matters more than absolute level; August 2024 carry unwind played out in 3 sessions. Daemon returns last + close 7 trading days ago so the consumer can compute weekly_change_pct themselves. Source: IBKR CASH/IDEALPRO FX (Symbol=USD, Currency=JPY, SecType=CASH) — routed via the dotted-pair classifier. If the gateway has no live/frozen FX tick, the row falls back to the latest HMDS MIDPOINT daily close and reports Status=stale; it is unavailable only when both the tick and midpoint history are unusable. Confirmation gate: speed is the depth — a fresh >= 2% weekly yen move is eligible after 1 session." + regimeRoleNote(rpc.RegimeIndicatorUSDJPY)

// USDJPYLookbackDays is the calendar-day window passed to the HMDS
// history fetch. The weekly-change math needs only 8 bars; a full year
// also anchors the 52-week range context. Exactly 365 — see
// HYGLookbackDays for the duration-unit knee.
const USDJPYLookbackDays = 365

func fetchRegimeUSDJPY(ctx context.Context, deps *regimeDeps) rpc.RegimeUSDJPY {
	out := rpc.RegimeUSDJPY{
		Symbol: "USD.JPY",
		Notes:  usdJpyNotes,
	}
	now := regimeNow(deps)

	// The snapshot seam subscribes "USD.JPY" by symbol, which
	// pkg/ibkr.classifySymbol routes to CASH/IDEALPRO/JPY (see commit
	// 6ac583c). A 0 result here means
	// either the gateway has no FX entitlement for this account or there
	// is no frozen tick to fall back on. Do not fabricate a live value;
	// if HMDS can provide daily MIDPOINT history below, rank from that as
	// stale daily context instead.
	fx := boundedSnapshot(ctx, deps, "USD.JPY", 5*time.Second)
	last, dt := fx.price, fx.dataType

	// Latest and 7-trading-days-ago close. FX history uses MIDPOINT bars
	// (defaultHistoricalWhat for CASH). See USDJPYLookbackDays for
	// the calendar-day window's size.
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := deps.history(hctx, "USD.JPY", USDJPYLookbackDays)
	hcancel()
	var latestHistoryClose float64
	var latestHistoryQuality *rpc.Quality
	switch {
	case err != nil:
		warnDeps(deps, "regime: USD.JPY history fetch failed: %v", err)
	case len(bars) < 8:
		warnDeps(deps, "regime: USD.JPY history insufficient bars: got %d, need 8", len(bars))
	default:
		latest := bars[len(bars)-1]
		if latest.Close > 0 {
			latestHistoryClose = latest.Close
			latestHistoryQuality = derivedQuality(historyBarAsOf(latest, now), "USD.JPY latest MIDPOINT daily close fallback")
		}
		// bars are oldest-first; pick the close from 7 trading days
		// before the most recent close.
		idx := len(bars) - 8
		if idx >= 0 {
			c7 := bars[idx].Close
			if c7 > 0 {
				out.Close7DAgo = new(c7)
				out.Close7DAgoQuality = derivedQuality(historyBarAsOf(bars[idx], now), "USD.JPY MIDPOINT bar t-7")
			}
		}
	}

	if last > 0 {
		out.Last = new(last)
		out.LastQuality = firmTickQuality(fx.observedAt, regimeNow(deps), dt, "USD.JPY CASH tick (IDEALPRO)")
		out.DataType = dt
	} else if latestHistoryClose > 0 {
		out.Last = new(latestHistoryClose)
		out.LastQuality = latestHistoryQuality
		out.DataType = regimeFreshnessDailyClose
	} else {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "USD.JPY: gateway delivered no FX tick and HMDS midpoint fallback was unavailable"
		return out
	}

	if out.Close7DAgo != nil && out.Last != nil {
		chg := (*out.Last - *out.Close7DAgo) / *out.Close7DAgo * 100
		out.WeeklyChange = &chg
	}
	if out.Last != nil {
		out.Range52W = range52WFromBars(bars, *out.Last, now)
	}

	if last > 0 && rpc.IsLiveDataType(dt) {
		out.Status = rpc.RegimeStatusOK
	} else {
		out.Status = rpc.RegimeStatusStale
	}
	if out.Close7DAgo == nil {
		out.FieldsMissing = append(out.FieldsMissing, "close_7d_ago")
	}
	if out.WeeklyChange == nil {
		out.FieldsMissing = append(out.FieldsMissing, "weekly_change_pct")
	}
	return out
}

var gammaNotes = "Combined SPY+SPX dealer gamma context. SPY and SPX are reported as separate per-index γ-zero readings because their price scales differ; the combined top level intentionally has no spot, zero_gamma, gap_pct, or gamma_sign. Regime thresholds are applied to each per_index entry: spot >2% above γ-zero is green/stabilizing, within ±2% is yellow/transition, and >2% below γ-zero is red/amplifying; when no crossing exists, a wholly long-γ sweep is green and a wholly short-γ sweep is red. The combined row uses per-index agreement and exposure weighting: both green => green, both red => red, a mixed book is red when the dominant/equal gamma exposure is red and yellow otherwise, no usable per-index profile => unranked. Methodology v3 (`bs-gamma-profile-v3-stickymoneyness-0dte-split`): BS gamma profile over 6 nearest non-0DTE-post-settlement expirations × the nearest 80 listed strikes per expiry inside the ±10% candidate window. The sweep reprices each leg's IV at the scenario-spot's moneyness via a per-expiry quadratic skew curve fitted at snapshot time — sticky-moneyness rather than sticky-IV. Curves that fail to fit fall back to sticky-IV for that expiry only and appear in `warning_details`. Each per-index envelope carries 0DTE, 1-7 DTE, and term γ-zero buckets because 0DTE flow can mask weekly/monthly positioning. Disclosure: the signed γ-zero applies the SqueezeMetrics-2017 \"dealers long calls, short puts\" convention, which the literature has materially deprecated since 2022 (SqueezeMetrics DDOI, SpotGamma TRACE, Glassnode taker-flow GEX). Treat the signed level as a regime hint; the dealer-hedging magnitude (`gamma_total_abs`, convention `sign-agnostic`) is a sign-convention agnostic gross gamma concentration read and is the more robust surface when customer-flow asymmetry is uncertain (e.g. covered-call ETF supply, autocallable hedging). When the gateway's model-computation engine is idle, the compute falls back to Black-Scholes Newton-Raphson on each option's bid/ask mid or prior-session close to back-solve IV; legs using the fallback are counted in derived_iv_legs. First regime call of an NY trading day auto-kicks the heavy compute; subsequent calls return the cached result. The envelope's summary, per_index, gamma_total_abs, and top_strikes are the primary agent/tooling surface. Confirmation gate: gamma is eligible only from a compute made during the current NY trading date with the gamma-weighted SPY/SPX gap at least 0.5% below gamma-zero (a wholly short-gamma profile is day-one eligible); a prior-date cache serves status=stale, stays visible, and is context only." + regimeRoleNote(rpc.RegimeIndicatorGammaZero)

func fetchRegimeGamma(ctx context.Context, s *Server) rpc.RegimeGammaZero {
	out := rpc.RegimeGammaZero{Notes: gammaNotes}
	// Reuse the existing handler: daemon startup normally prewarms the cache,
	// and kickOrJoin owns any needed RTH refresh. WaitMs=0 returns the served
	// last-good immediately while a 15-minute soft-TTL refresh runs behind it;
	// without a last-good it returns the current cold/computing state.
	envelope, err := s.handleGammaZeroSPX(ctx, &rpc.Request{
		Method: rpc.MethodGammaZeroSPX,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		out.Status = rpc.RegimeStatusError
		out.Envelope = rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusError, Error: err.Error()}
		return out
	}
	out.Envelope = *envelope
	switch envelope.Status {
	case rpc.GammaZeroStatusReady:
		out.Status = rpc.RegimeStatusOK
		// Cadence-relative staleness: gamma is intraday-capable during
		// option RTH and its inputs roll at the open (the cached profile
		// still contains the prior day's now-expired 0DTE exposure), so a
		// compute from a prior NY TRADING DATE is overdue — status stale,
		// band still visible for awareness, never confirmation-eligible.
		// A Friday-evening compute read on Saturday stays fresh: no newer
		// observation can exist until Monday. This closes the path where a
		// 22:19-prior-evening cache confirmed "contemporaneous" stress.
		if envelope.Result != nil && !envelope.Result.AsOf.IsZero() &&
			nyTradingSessionKey(nyTime(envelope.Result.AsOf)) != nyTradingSessionKey(nyDateNow()) {
			out.Status = rpc.RegimeStatusStale
		}
		if envelope.Result != nil {
			// Both scalars derive from the same compute, so AsOf is the
			// compute's completion timestamp. ZeroGamma is modelled (the
			// BS sweep's interpolation); GammaTotalAbs is the firmer
			// sign-agnostic notional aggregated from OI+IV observations
			// — still an estimate because per-leg coverage varies.
			//
			// When DerivedIVLegs == PricedLegCount, every IV in the compute came
			// from the BS-IV Newton-Raphson fallback against option quote
			// mids or prior-session closes. The Source string disclosure
			// surfaces that to the --explain reader without making the
			// fallback look like a live model tick.
			source := envelope.Result.Method
			if r := envelope.Result; r.DerivedIVLegs > 0 && r.DerivedIVLegs == r.PricedLegCount {
				source = r.Method + " · BS-IV from option quote/close fallback"
			}
			out.ZeroGammaQuality = modelledQuality(gammaInputAsOf(envelope.Result), source)
			out.GammaTotalAbsQuality = derivedQuality(envelope.Result.AsOf, "BS-sweep |Γ|·OI·spot²")
			if envelope.Result.Scope != rpc.GammaZeroScopeCombined {
				out.HorizonAgreement = classifyHorizonAgreement(envelope.Result)
			}
		}
	case rpc.GammaZeroStatusComputing:
		out.Status = rpc.RegimeStatusComputing
	case rpc.GammaZeroStatusCold:
		// Cold means no usable last-good exists and no compute is in flight.
		// Automatic refresh is deliberately not due off-hours, so map it to
		// Unavailable just as breadth maps its own cold state below.
		out.Status = rpc.RegimeStatusUnavailable
	case rpc.GammaZeroStatusError:
		out.Status = rpc.RegimeStatusError
	default:
		out.Status = rpc.RegimeStatusError
	}
	return out
}

var breadthNotes = "S&P 500 constituent breadth, method constituent-fanout-50/200dma+nh-v3: 50- and 200-session SMA participation plus latest close versus the preceding 252 closes. Each measurement discloses its own coverage. Missing history is unavailable, not zero. Refresh follows the equity close plus a 35-minute settle pad. Existing 50-DMA bands are >55 green, 40–55 yellow, <40 red; eligibility requires <=38% for two sessions or <=30% on day one. Secondary breadth adds context without changing policy." + regimeRoleNote(rpc.RegimeIndicatorBreadth)

func fetchRegimeBreadth(ctx context.Context, s *Server) rpc.RegimeBreadth {
	out := rpc.RegimeBreadth{Notes: breadthNotes}
	envelope, err := s.handleBreadthSPX(ctx, &rpc.Request{
		Method: rpc.MethodBreadthSPX,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		out.Status = rpc.RegimeStatusError
		return out
	}
	out.Envelope = *envelope

	// State on the envelope is the single source of truth — replaces
	// the pre-v0.27.3 side-channel that called s.breadth.IsRefreshing()
	// separately and tried to disambiguate (value==0 AND history==[])
	// heuristically. A warm refresh keeps the last good snapshot ranked
	// as ready and exposes progress through envelope.Refreshing.
	switch envelope.State {
	case rpc.BreadthStateComputing:
		out.Status = rpc.RegimeStatusComputing
		return out
	case rpc.BreadthStateCold:
		out.Status = rpc.RegimeStatusUnavailable
		return out
	}
	// "ready" and "degraded" both carry a populated envelope — degraded
	// means the engine serves its last-good snapshot while below-coverage
	// refreshes keep retrying, which is a freshness question, not a
	// missing-data one. The session check below stamps it stale when the
	// snapshot is genuinely behind.

	// The value is computed (not a live gateway tick). derivedQuality
	// is the right shelf — it tags FreshnessClass=derived,
	// Confidence=estimate so renderers don't mistake this for a
	// firm-tick reading.
	out.ValueQuality = derivedQuality(envelope.AsOf, envelope.Method)
	// Echo the five sub-fields onto the regime row so a consumer
	// doesn't have to dig into the nested envelope for the standard
	// breadth view that informs the band.
	out.PctAbove50DMA = envelope.PctAbove50DMA
	out.PctAbove200DMA = envelope.PctAbove200DMA
	out.NewHighsToday = envelope.NewHighsToday
	out.NewLowsToday = envelope.NewLowsToday
	out.NetNewHighsPct = envelope.NetNewHighsPct
	out.Status = rpc.RegimeStatusOK
	// Staleness is session-based. A Friday close remains current
	// through the weekend and until Monday's post-close refresh window;
	// the wall-clock AsOf is only a fallback for older envelopes that
	// predate SessionKey on the wire.
	if breadthEnvelopeStale(envelope, time.Now()) {
		out.Status = rpc.RegimeStatusStale
	}
	return out
}

func breadthEnvelopeStale(envelope *rpc.BreadthSPXResult, now time.Time) bool {
	if envelope == nil {
		return true
	}
	if envelope.SessionKey != "" {
		return envelope.SessionKey != spx.CompletedSessionKey(now)
	}
	return now.Sub(envelope.AsOf) > 30*time.Hour
}

// ----------------------------------------------------------------------------
// Helpers shared across the per-indicator fetchers.

func officialDailyQuality(date time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           date,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceFirm,
		Source:         source,
	}
}

func officialDerivedQuality(date time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           date,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceFirm,
		Source:         source,
	}
}

func statusForOfficialDaily(date time.Time, now time.Time) string {
	if date.IsZero() {
		return rpc.RegimeStatusError
	}
	if seriesObservationAge(date, now) > 7*24*time.Hour {
		return rpc.RegimeStatusStale
	}
	return rpc.RegimeStatusOK
}

func minTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

// warnDeps is the per-deps log shim. Production deps wire logWarnf to
// the daemon logger; tests inject a capture closure; nil is a no-op
// for the rare caller that doesn't care.
func warnDeps(d *regimeDeps, format string, args ...any) {
	if d == nil || d.logWarnf == nil {
		return
	}
	// An input the broker refuses is named in the publication
	// (regimeGapWarnings), not logged as a fault on every refresh.
	for _, arg := range args {
		if err, ok := arg.(error); ok && brokerRefusal(err) != nil {
			return
		}
	}
	d.logWarnf(format, args...)
}

// regimeDependencyWarnf is the production logWarnf. A regime input that fails
// while the gateway outage owner holds an incident (transport loss, pending
// dial, backend-link loss and its restore settle) is that outage's symptom:
// it logs at debug through logGatewayDependency and warns otherwise: 3 of 4
// regime dependency warnings once landed within 10 s of a backend-link loss
// the connector had already announced. Dependents of an owned outage log
// through the owner.
func (s *Server) regimeDependencyWarnf(format string, args ...any) {
	if s.logGatewayDependency(fmt.Sprintf(format, args...)) || s.logger == nil {
		return
	}
	s.logger.Warnf(format, args...)
}

// firmTickQuality builds a Quality for a value that came directly from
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

// derivedQuality builds a Quality for a value computed from historical
// bars (e.g. a 50-day SMA or a 252-bar max). The freshness class is
// "derived" because the value reflects the most recent close anchoring
// the bar fetch, not a live tick; confidence is "estimate" — a fallback
// when a firm tick was unavailable or always-derived by methodology.
func derivedQuality(at time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceEstimate,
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

// historyBarSessionDate returns the bar's trading-session date label as
// YYYY-MM-DD. The HMDS Date string is authoritative (it is the session
// label as the gateway reported it); the date of bar.Time in its own
// location is the fallback. No zone conversion happens here — shifting
// a UTC-midnight stamp into market time would relabel the bar onto the
// prior NY date. "" means unlabelable.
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

// modelledQuality builds a Quality for a value produced by a model
// (currently only the gamma compute's zero-flip estimate). The Source
// field carries the method token so consumers can deep-link to the
// methodology disclosure without re-reading the spec doc.
func modelledQuality(at time.Time, method string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessModelled,
		Confidence:     rpc.ConfidenceProxy,
		Source:         method,
	}
}

// regimeSettledHistory is sym's daily bars with any bar of a session not yet
// settled left out (settledBars, the regime gate's rule).
func regimeSettledHistory(ctx context.Context, deps *regimeDeps, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	if deps.settledHistory != nil {
		return deps.settledHistory(ctx, sym, days)
	}
	bars, err := deps.history(ctx, sym, days)
	now := regimeNow(deps)
	return settledBarsAt(bars, now, now), err
}

// averageClose returns the simple average of the last N daily closes
// from a bars slice (oldest-first). Returns 0 if the slice has
// fewer than N rows so the caller can distinguish "computed" from
// "insufficient data."
func averageClose(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) < n {
		return 0
	}
	sum := 0.0
	tail := bars[len(bars)-n:]
	for _, b := range tail {
		sum += b.Close
	}
	return sum / float64(n)
}

// averageRun is the current run of closes on one side of their n-close
// average, each close against the average that includes it and on the row's
// own rule (at or above reads above). Nil when the bars do not reach back to
// the close that started the run, so a since date is never a guess.
func averageRun(bars []ibkrlib.HistoricalBar, n int) *rpc.RegimeAverageRun {
	side := func(i int) string {
		if bars[i].Close >= averageClose(bars[:i+1], n) {
			return "above"
		}
		return "below"
	}
	last := len(bars) - 1
	if last < n {
		return nil
	}
	want := side(last)
	start := last
	for start > n-1 && side(start-1) == want {
		start--
	}
	if start == n-1 {
		return nil
	}
	since, through := historyBarSessionDate(bars[start]), historyBarSessionDate(bars[last])
	if since == "" || through == "" {
		return nil
	}
	return &rpc.RegimeAverageRun{Side: want, Since: since, Sessions: last - start + 1, Through: through}
}

// maxHigh returns the largest High over the last N daily bars
// (oldest-first). If the slice has fewer than N rows the whole slice
// is scanned — partial data is still useful for the 52w-high fallback
// where the indicator needs a best-effort upper bound. Returns 0 only
// on an empty slice.
func maxHigh(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) == 0 {
		return 0
	}
	tail := bars
	if len(bars) > n {
		tail = bars[len(bars)-n:]
	}
	hi := 0.0
	for _, b := range tail {
		if b.High > hi {
			hi = b.High
		}
	}
	return hi
}

// classifyHorizonAgreement compares the gamma compute's three
// horizon-bucketed regimes (0DTE, 1-7, term) and names how they relate.
// A bucket's regime comes from rpc.GammaMeasuredRegime: the sign of gamma
// exposure at spot when the bucket carries profile metrics, otherwise its
// zero-gamma gap or, when no crossing exists, its one-sided GammaSign.
// Returns one of the documented HorizonAgreement strings — see
// rpc.RegimeGammaZero.HorizonAgreement for the meanings.
//
// v3 split semantics — three buckets instead of v2's two:
//
//	"all_long"             every bucket is long-gamma
//	"all_short"            every bucket is short-gamma
//	"all_transition"       every bucket reads transition (within ±2% of
//	                       its γ-zero)
//	"diverge:0dte_vs_term" 0DTE and term read different regimes
//	                       (highest-information case — short-fuse flow
//	                       disagrees with monthly positioning)
//	"agree:partial_long"   only two buckets are usable and they agree
//	                       (likewise _short and _transition)
//	"diverge:partial"      some mixed pattern across the three buckets
//	                       that isn't the 0DTE-vs-term split — e.g.
//	                       1-7 alone disagrees, or only two buckets
//	                       are usable and they disagree
//	"0dte_only"            only the 0DTE bucket has a usable regime
//	"1to7_only"            only the 1-7 bucket has a usable regime
//	"term_only"            only the term bucket has a usable regime
//	""                     no bucket has a usable regime
func classifyHorizonAgreement(c *rpc.GammaZeroComputed) string {
	if c == nil || c.SpotUnderlying <= 0 {
		return ""
	}
	buckets := []struct {
		name   string
		regime string
	}{
		{"0dte", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGamma0DTE, c.GammaSign0DTE, c.ProfileMetrics0DTE)},
		{"1to7", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGamma1to7, c.GammaSign1to7, c.ProfileMetrics1to7)},
		{"term", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGammaTerm, c.GammaSignTerm, c.ProfileMetricsTerm)},
	}
	var usable []struct {
		name   string
		regime string
	}
	for _, b := range buckets {
		if b.regime != "" {
			usable = append(usable, b)
		}
	}
	switch len(usable) {
	case 0:
		return ""
	case 1:
		return usable[0].name + "_only"
	}
	first := usable[0].regime
	allSame := true
	for _, b := range usable[1:] {
		if b.regime != first {
			allSame = false
			break
		}
	}
	if allSame && len(usable) == 3 {
		return "all_" + strings.TrimSuffix(first, "_gamma")
	}
	if buckets[0].regime != "" && buckets[2].regime != "" && buckets[0].regime != buckets[2].regime {
		return "diverge:0dte_vs_term"
	}
	if !allSame {
		return "diverge:partial"
	}
	return "agree:partial_" + strings.TrimSuffix(first, "_gamma")
}
