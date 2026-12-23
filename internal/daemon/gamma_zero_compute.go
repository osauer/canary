// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Default calibration window for the zero-gamma compute. Tuned for
// the trader-side review: 6 expirations beats the SpotGamma 4-expiry
// default in nominal coverage; ±10 % strike width defines the candidate
// window and the nearest-80-strikes cap keeps the leg count reasonable;
// ±15 % sweep range comfortably brackets the typical zero crossing
// without inflating the profile point count.
//
// WorkerCount 4 matches the documented safe gateway throttle elsewhere
// in this package (handleChainFetch, around handlers.go:1628). Bumping
// it requires retuning AcquireMarketDataSlot and is a deliberate
// follow-up, not a v1 knob.
const (
	defaultExpiryCount    = 6
	defaultStrikeWidthPct = 0.10
	defaultSweepRangePct  = 0.15
	defaultWorkerCount    = 4

	// maxGammaStrikesPerExpiry caps the listed strikes walked for each
	// expiry after the ±StrikeWidthPct filter and ATM-outward ordering.
	// This keeps the default fan-out at 6 × 80 × 2 = 960 option legs,
	// matching the compute budget below. It is especially important for
	// SPX/SPXW, where 5-point strike grids inside ±10% can otherwise
	// expand to 3k+ subscriptions outside RTH with little extra signal.
	maxGammaStrikesPerExpiry = 80

	// Horizon bucket boundaries in fractional years.
	//
	// v3 split (M4): three buckets instead of v2's two —
	//
	//   0DTE      DTE == 0 in trading-class settlement years  ≈ 0
	//   1-7 DTE   0 < DTE ≤ 7 days
	//   term      DTE > 7 days
	//
	// Cboe 2025 data shows 0DTE = ~59% of SPX volume, so isolating it
	// from the 1-7 weekly flow is the regime-meaningful split — lumping
	// them together (v2's "near" bucket) muddied the signal.
	//
	// Hardcoded rather than parameterised on GammaZeroParams — these
	// are regime-meaningful boundaries, not tunable knobs.
	zeroDTECutoffYears = 1.0 / 365.0 // strictly-less-than: anything inside one calendar day is "0DTE"
	nearDTECutoffYears = 7.0 / 365.0 // upper bound on the 1-7 bucket; >7 falls in term

	// sweepPoints is the number of (spot, GEX) samples in the profile.
	// 601 points across [0.85, 1.15] × spot ≈ 0.05 % per point;
	// gammaSweep adds nodes at spot, at in-range strikes and around
	// near-expiry strikes on top of that even grid.
	sweepPoints = 601

	// topStrikesK is the number of concentration rows on the result —
	// enough for a renderer to draw the "call wall / put wall" view
	// without flooding the JSON payload.
	topStrikesK = 10

	// Throttle-signal abort. The option-chain fan-out makes hundreds
	// of reqContractDetails calls in close succession; the gateway can
	// rate-limit by returning empty contractDataEnd responses ("no
	// security definition") instead of real details. Continuing the
	// fan-out under that condition just deepens the rate-limit hole.
	//
	// Rule: after at least throttleSampleSize completions, if the
	// observed contract-resolve failure ratio exceeds throttleAbortPct,
	// stop launching new fetches and surface a "throttled" warning on
	// whatever we managed to collect.
	//
	// 50 / 5 % numbers are conservative — 50 is a meaningful sample
	// floor without delaying the abort, and 5 % is well above the
	// expected baseline of zero (every strike we enqueue came from the
	// gateway's own list, so a healthy session should hit ~0 % resolve
	// failures).
	throttleSampleSize = 50
	throttleAbortPct   = 0.05

	// computeETA is the static initial seconds-to-complete estimate the
	// cache stamps on a fresh kickoff. Calibration after the v0.24.x
	// IV-source fix:
	//   6 expirations × ~80 strikes × 2 sides ≈ 960 legs (worst case)
	//   actual landing rate ≈ 1-2 s/leg on warm contract cache
	//   960 / 4 workers × 1.5 s/leg ≈ 6 min worst case
	//   typical wall-clock 2-4 min.
	// 240s is the new conservative midpoint.
	computeETA = 240

	// earlyAbortAfter is how long the fan-out runs before checking
	// whether any leg has landed in the aggregator. Healthy runs see
	// their first usable leg within seconds; 30 s of total silence
	// means the gateway is not delivering the OPTION_COMPUTATION / OI
	// ticks the compute needs, and the right thing is to fail fast
	// with an actionable error instead of grinding for minutes.
	earlyAbortAfter = 30 * time.Second

	// optionOpenInterestGrace is the short post-IV wait before a gamma
	// worker unsubscribes an option leg. IV/model ticks can arrive before
	// the one-shot OI tick (27/28); reading OI immediately after IV lands
	// turns a healthy subscription into a zero-OI leg. Keep this non-
	// gating and bounded so missing OI remains a data-quality warning,
	// not a new fan-out bottleneck.
	optionOpenInterestGrace = 750 * time.Millisecond

	// gammaMethodToken is the stable wire token consumers (renderers,
	// cache method-mismatch gate) compare against to confirm the
	// methodology. v3 carries two breaking changes from v2: horizon
	// split is now 0DTE / 1-7 / >7 (was ≤7 / >7), and the per-leg
	// snapshot gamma is BS-recomputed from captured IV rather than
	// read from the gateway's optional Greeks tick (fixes a v2 race
	// where IV-but-no-Greeks legs contributed 0 to GammaTotalAbs). v4
	// reports the zero crossing nearest spot, fits skew per trading
	// class and expiry, and moves each leg's observed IV along its
	// curve instead of replacing it with the fitted value.
	gammaMethodToken = "bs-gamma-profile-v4-local-sign-class-skew"

	// MinLegCoverageFraction is the persist-or-not threshold: a
	// compute whose successful-leg fraction falls below this is
	// surfaced as an error (not a warning-flagged result), so the
	// existing gammaErrorRetryTTL machinery in gamma_zero_cache
	// re-attempts on the next call within the same NY trading
	// session. Mirrors breadth's MinCoverageFraction = 0.80 pattern
	// at internal/breadth/spx/types.go: "did not converge" runs are
	// not stored as session truth.
	//
	// Why 0.2 (vs breadth's 0.8): the OI-weighted gamma compute
	// concentrates near ATM, so missing far-OTM legs has small
	// impact on the zero-gamma estimate. ATM strikes are the most
	// liquid and resolve first; 20% coverage typically captures the
	// ATM ±5% band that dominates the gamma profile. Below 20% the
	// signal is too thin to band reliably.
	//
	// Lowered from 0.5 (v0.28.x) to 0.2 (v0.29.0): empirically the
	// IBKR gateway's OPT model-tick delivery is bursty during RTH —
	// landing 20-40% of legs within the per-leg budget is typical,
	// not a degraded run. The previous 0.5 threshold was discarding
	// usable results and forcing a 60s retry cooldown that left the
	// dashboard "computing" for 5-10 minutes. 0.2 is more honest
	// about what the gateway will deliver while still gating on
	// enough signal to compute a meaningful γ-zero.
	MinLegCoverageFraction = 0.2
)

// gammaMethodologyCitations is the short bibliography the compute
// stamps on every result envelope. Surfaced via
// GammaZeroComputed.MethodologyCitations so renderers can show the
// citations alongside the headline numbers without consulting
// out-of-band documentation. Order is significant: most relevant to
// the headline first.
var gammaMethodologyCitations = []string{
	"Perfiliev (2022) — BS-sweep baseline",
	"Derman / Daglish-Hull-Suo — sticky-moneyness skew dynamics",
	"SqueezeMetrics (2017) — naive-sign GEX, deprecated 2022+",
	"Cboe (2023) — SPX 0DTE market impact: net dealer positioning requires participant and trade-direction data",
}

// checkLegCoverage returns nil if the fan-out's leg-landing fraction
// passes MinLegCoverageFraction; otherwise an error describing the
// shortfall. Throttle-attribution is folded into the message when the
// gateway visibly throttled the fan-out, so the diagnostic names the
// likely cause without the caller having to combine two signals.
//
// Extracted so the persistence gate has a unit-testable surface
// independent of the full compute fixture (which requires a live
// connector). Pattern mirror of breadth's MinCoverageFraction at
// internal/breadth/spx/types.go: do not persist runs that did not
// converge.
func checkLegCoverage(landed, total int, throttled bool) error {
	if total == 0 {
		// Defensive zero-divide guard. The only way to reach here
		// with total==0 is a misconfigured request (no expirations
		// × strikes), which normalizeGammaParams already prevents —
		// but treating "no jobs" as an error rather than letting
		// coverage = NaN through is the right posture.
		return fmt.Errorf("low leg coverage: empty jobs list — no chain to compute over")
	}
	coverage := float64(landed) / float64(total)
	if coverage >= MinLegCoverageFraction {
		return nil
	}
	throttledHint := ""
	if throttled {
		throttledHint = " (gateway throttled the fan-out)"
	}
	return fmt.Errorf("low leg coverage: %d/%d legs landed (%.0f%%), below minimum %.0f%%%s — not persisting; gammaErrorRetryTTL will let the next call re-attempt", landed, total, coverage*100, MinLegCoverageFraction*100, throttledHint)
}

// legData carries the per-leg inputs the aggregator needs from the
// fan-out into the sweep. Captured at fetch time; iv stays fixed
// during the spot sweep (a documented v1 limitation — sticky-strike
// skew is on the deferred backlog).
//
// tradingClass disambiguates SPX-class AM-monthlies from SPXW-class
// PM-weeklies on shared third-Friday dates. For single-class
// underlyings (SPY) the field equals the symbol. The settlement
// instant in dteYears branches on it.
type legData struct {
	expiryYMD    string
	dte          float64 // years; positive
	strike       float64
	right        string // "C" | "P"
	tradingClass string // "SPY" | "SPX" | "SPXW" | …
	isCall       bool
	iv           float64
	ivSource     string
	oi           int64
	oiObserved   bool
	oiLive       bool
	oiCarried    bool
	oiObservedAt time.Time
	// gamma is the gateway-supplied model-computation gamma at the
	// snapshot spot; used for the at-spot aggregate. The sweep
	// recomputes gamma via Black-Scholes for each scenario spot.
	gammaAtSnapshot float64
}

type gammaLegSpec struct {
	expiryYMD    string
	expiryDate   string
	strike       float64
	right        string
	tradingClass string
}

// legResult is the per-leg payload returned by a legFetcher. Bundled as
// a struct because adding the BS-IV-derived flag pushed the original
// 5-tuple into "what do these positional booleans mean" territory.
//
// OK reports whether IV landed (from the gateway's model tick or the
// BS-IV fallback) within budget — the aggregator only counts a leg when
// OK is true. OI is opportunistic (may be 0 for inactive strikes off-
// hours) and does not gate OK; a leg with γ but no OI contributes 0 to
// dealer GEX and still enriches the IV surface for skew fitting.
//
// Throttle reports a contract-resolve failure on a strike that came
// from the gateway's own enumeration. The aggregator counts these in
// the noContract tally that drives the throttle abort. Soft drops
// (subscribed but data didn't land) leave Throttle false: they're
// skip-this-leg without raising the throttle alarm.
//
// IVDerived is true when the IV was back-solved from an observed
// option price (Black-Scholes Newton-Raphson) rather than pushed by
// the gateway as a model-computation tick. Pre-market the model
// engine doesn't fire because there's no live option flow; the
// fallback path lets the compute still produce a number, at the cost
// of using yesterday's close as the price anchor. Surfaced to the
// caller so the result envelope can disclose how many legs used the
// fallback.
type legResult struct {
	OI         int64
	OIObserved bool
	IV         float64
	Gamma      float64
	IVDerived  bool
	IVSource   string
	OK         bool
	Throttle   bool
	Failure    string
}

const (
	gammaLegFailureContractMissing      = "contract_missing"
	gammaLegFailureTimeout              = "timeout"
	gammaLegFailurePacing               = "pacing"
	gammaLegFailureFarm                 = "farm"
	gammaLegFailureEntitlement          = "entitlement"
	gammaLegFailureSubscriptionRejected = "subscription_reject"
	gammaIVSourceModelTick              = "model_tick"
	gammaIVSourceLiveMid                = "derived_live_mid"
	gammaIVSourcePrevClose              = "derived_prev_close"
	gammaOISourceLiveObserved           = "live_observed"
	gammaOISourceCarriedForward         = "carried_forward"
	gammaOISourceMissing                = "missing"
	gammaOISourceMixed                  = "mixed"
)

// computeGammaZeroFor runs the full Phase 2 compute for one underlying.
// The caller (the cache's background goroutine) supplies a ctx bounded
// only by daemon shutdown — not RPC deadlines — and an atomic progress
// counter the fan-out updates as it advances. Returns a populated
// result on success or a classified error on failure (stale spot, no
// usable legs, gateway disconnect).
//
// `underlying` is the symbol whose option chain drives the compute —
// "SPY" or "SPX" today. The function is structurally
// single-underlying: callers that want SPY+SPX run it once per
// underlying and aggregate at a higher layer.
//
// Underlying choice notes (carried forward from the SPY-only era):
// SPY has continuous extended-hours quoting on SMART/ARCA, a single
// trading class (so the secDefOptParams response is a clean per-expiry
// strike grid rather than a multi-class superset that triggers spurious
// "no security definition" errors), and active dealer hedging flow
// that produces real IV ticks pre-market. SPX (the index) by contrast
// has no spot trading outside RTH, so IBKR's model-computation engine
// doesn't push IV ticks for SPX options off-hours, and an SPX-only
// off-hours compute will land few legs. The BS-IV fallback and a
// permissive MinLegCoverageFractionSPX (~0.05) are the off-hours
// posture.
//
// Methodology (bs-gamma-profile-v4-local-sign-class-skew):
//
//  1. Snapshot SPY spot. Refuse on stale (data_type != live and not
//     empty-pending) — the compute is anchored on a single spot and a
//     known-bad spot poisons everything downstream.
//
//  2. Enumerate expirations + listed strikes via FetchOptionExpiryStrikes.
//
//  3. Pick the nearest N non-0DTE-post-settlement expirations. The
//     0DTE filter is the *evening* of expiration day in NY: at 09:30
//     ET on a 3rd Friday expiry, we still include it; at 16:15 ET
//     on any expiry day, we drop it.
//
//  4. Per expiry, filter listed strikes to those within ±StrikeWidthPct
//     of spot, then cap to the nearest strikes by moneyness. Far-OTM
//     strikes contribute negligibly to dealer GEX and just inflate the
//     leg count / gateway pressure.
//
//  5. Fan-out per-leg subscriptions at WorkerCount concurrency. Each
//     worker captures OI + IV + gateway-Γ for one (expiry, strike,
//     right). Failures (no OI, no IV, gateway dropout) are dropped
//     from the aggregate; the leg count surfaces on the result so
//     consumers can flag low-coverage runs.
//
//  6. Aggregate at spot:
//     dealer GEX = Σ sign(right) × Γ_leg × OI_leg × 100 × spot² × 0.01
//     |gex|      = Σ          |Γ_leg| × OI_leg × 100 × spot² × 0.01
//     The sign convention assumes the 2018 Perfiliev default
//     (long calls, short puts) — documented as a regime hint, not a
//     dollar-precise level.
//
//  7. Sweep spot ∈ [1−SweepRangePct, 1+SweepRangePct] × snapshot_spot
//     in sweepPoints steps. For each scenario spot, recompute Γ_leg
//     via gammastore.BSGamma with the leg's captured IV and DTE (sticky-IV
//     during sweep; documented v1 limitation). Sum signed
//     contributions to build the profile.
//
//  8. Find the zero crossing on the swept profile via linear interp;
//     compute GapPct from spot.
//
//  9. Rank legs by |Γ × OI| at snapshot spot; surface the top
//     topStrikesK as the magnitude signal (sign-agnostic, robust to
//     the dealer-positioning assumption).
//
// On any step's failure the function returns a classified error;
// step-internal partial failures (e.g., 50/960 legs dropped) attach a
// structured warning instead and continue.
func computeGammaZeroFor(
	ctx context.Context,
	c *ibkrlib.Connector,
	underlying string,
	params rpc.GammaZeroParams,
	fetch legFetcher,
	now func() time.Time,
	progress *atomic.Int32,
	logger gammaLogger,
	stopping func() bool,
	oiStore *gammastore.OpenInterestStore,
	grids *gammastore.ExpiryGridStore,
) (*rpc.GammaZeroComputed, error) {
	if c == nil {
		return nil, ibkrlib.ErrIBKRUnavailable
	}
	if gammaBackendLinkDown(c) {
		return nil, errGammaBackendLinkDown
	}
	if fetch == nil {
		fetch = productionLegFetcher
	}
	if now == nil {
		now = time.Now
	}
	sym := strings.TrimSpace(strings.ToUpper(underlying))
	if sym == "" {
		return nil, fmt.Errorf("zero-gamma: empty underlying symbol")
	}
	log := gammaLogf{inner: logger}
	params = normalizeGammaParams(params)
	startWall := now()
	oiState, oiStateErr := loadGammaOIStateForCompute(oiStore)
	if oiStateErr != nil {
		log.Warnf("gamma.oi_store.load err=%v", oiStateErr)
	}
	log.Infof("gamma.kickoff underlying=%s workers=%d expiry_count=%d strike_width_pct=%.2f sweep_range_pct=%.2f",
		sym, params.WorkerCount, params.ExpiryCount, params.StrikeWidthPct, params.SweepRangePct)

	progress.Store(2)
	spot, dataType, err := gammaComputeSpot(ctx, c, sym, startWall)
	if err != nil {
		return nil, err
	}
	spotAt := now()

	// 2. Expirations + strikes. The secDefOptParams response is large
	// and streams in over tens of seconds for SPX — see
	// gammaExpiriesFetchTimeout for the measured budget rationale. A
	// failed live fetch falls back to the persisted expiry grid when a
	// recent one exists (expiries_stale warning discloses the age).
	//
	// Branch on underlying: SPX is multi-class (SPX-AM monthlies +
	// SPXW-PM weeklies share third-Friday dates as distinct contracts),
	// so it pulls the classed strike grid and applies a per-class
	// settlement cutoff. SPY-style single-class underlyings keep the
	// existing merged-across-classes path; tradingClass on each leg is
	// just the symbol.
	progress.Store(5)
	picked, gridFallback, err := buildPickedExpirations(c, sym, spotAt, params.ExpiryCount, grids, log)
	if err != nil {
		return nil, fmt.Errorf("zero-gamma: fetch %s expiries: %w", sym, err)
	}
	if len(picked) == 0 {
		return nil, fmt.Errorf("zero-gamma: no usable %s expirations after 0DTE filtering", sym)
	}
	if gridFallback != nil {
		log.Warnf("gamma.expiries: %s live fetch failed (%v); using cached grid as_of=%s (%dd old)",
			sym, gridFallback.liveErr, gridFallback.asOf.Format(time.RFC3339), gridFallback.staleDays(spotAt))
	}
	progress.Store(10)

	collection := newGammaCollectionDiagnostics(sym, picked)
	jobs, strikeBudgetCapped := gammaStrikeJobs(picked, spot, params.StrikeWidthPct, collection)
	if len(jobs) == 0 {
		return nil, fmt.Errorf("zero-gamma: no %s strikes within ±%.0f%% of spot %.2f",
			sym, params.StrikeWidthPct*100, spot)
	}
	log.Infof("gamma.jobs total=%d picked=%d spot=%.2f", len(jobs), len(picked), spot)

	// 4b. Bulk-prewarm contracts and drop jobs the gateway does not list —
	// the load-bearing round-trip and throttle optimisation (rationale on
	// prewarmGammaContracts).
	jobs, err = prewarmGammaContracts(ctx, c, sym, picked, jobs, collection, log, now)
	if err != nil {
		return nil, err
	}
	if gammaBackendLinkDown(c) {
		return nil, errGammaBackendLinkDown
	}

	// Keep the connection's current market-data mode. The ordinary path is
	// type 2 (frozen-aware); the single retry after a typed RTH 354 holds a
	// type-3 lease around this whole fan-out.
	// Verified live: the live chain read for SPY (chain.fetch) works
	// off-hours via the same handleOptionComputation routing the gamma
	// fan-out depends on — both run under type=2 and the chain read reliably
	// gets model ticks per leg.
	//
	// The prior v0.28 switch to type=1 was meant to chase OI ticks
	// (27/28) which type=2 doesn't push, but empirically type=1 also
	// fails to deliver OI off-hours (10/1260 in the last failed run) AND
	// suppresses the model ticks the IV path depends on. The legFetcher
	// now treats OI as opportunistic — see the productionLegFetcher
	// comment — so this trade-off goes away.

	// 5. Fan-out over the worker pool. The abort machinery and per-leg
	// aggregation live on gammaLegFanout; everything it learns comes back
	// through its stats so the assembly stages below stay lock-free.
	fan := &gammaLegFanout{
		c:          c,
		sym:        sym,
		spot:       spot,
		spotAt:     spotAt,
		dataType:   dataType,
		fetch:      fetch,
		workers:    params.WorkerCount,
		progress:   progress,
		collection: collection,
		oiState:    oiState,
		startWall:  startWall,
		log:        log,
		linkDown:   func() bool { return gammaBackendLinkDown(c) },
		stopping:   stopping,
	}
	legs, liveOIUpdates, stats, err := fan.run(ctx, jobs)
	if err != nil {
		return nil, err
	}
	progress.Store(85)

	// 6-7. Sweep + aggregate.
	//
	// Build the per-class, per-expiry skew curves first — the sweep
	// moves each leg's observed IV along its curve to the scenario
	// spot's moneyness rather than holding the snapshot IV fixed.
	// Curves are fitted on calls AND puts pooled (put-call parity makes
	// them lie on the same surface). A curve marked !ok (< 3 IV points,
	// or degenerate solve) or one that turns non-positive inside its
	// range falls back to sticky-IV for that class and expiry alone —
	// surfaced as a "skew_fallback:CLASS:YYYYMMDD" warning.
	skewByExpiry, skewFitQuality, skewFallbacks := buildSkewCurves(legs, spot)
	// At-spot aggregate: Σ |Γ_i| × OI_i × multiplier × spot² over all
	// legs, sign-agnostic by construction. v3 fix (B1): derive the
	// per-leg gamma via Black-Scholes from the captured IV at snapshot
	// spot rather than reading the gateway's optional Greeks tick. The
	// v2 code path read r.Gamma which the productionLegFetcher only
	// populated when OptionGreeks returned a non-empty row — but
	// the IV-poll loop exits as soon as IV > 0, so an IV-arrived-but-
	// Greeks-haven't race left gammaAtSnapshot = 0 and every such leg
	// contributed 0 to the magnitude. Off-hours, where the model-tick
	// engine is bursty, this cancelled out most legs and the sum
	// landed at $0. Recomputing via gammastore.BSGamma matches the sweep's recipe
	// at the snapshot point (internally consistent) and is non-zero
	// whenever IV > 0 — which is the OK-leg invariant.
	// Carry the snapshot-recomputed gamma onto each leg so
	// rankTopStrikesByAbsGEX picks up the same value; otherwise the
	// top-strikes table and the magnitude row would diverge for the
	// same race-affected legs.
	legDiagnostics := buildGammaLegDiagnostics(sym, legs, spot)
	gexLegs, gammaTotalAbs := prepareGEXLegs(legs, spot)
	if len(gexLegs) == 0 {
		diagnostic := gammaSourceFailureDiagnostic(
			sym, spot, spotAt, dataType, picked, legs, stats.derivedIVs, legDiagnostics, collection.finish(time.Since(startWall)),
			params, startWall, now(),
		)
		return diagnostic, fmt.Errorf("zero-gamma: no usable GEX legs: %d priced legs landed, but none had non-zero open-interest-weighted gamma (%s)",
			len(legs), formatGammaLegDiagnostics(legDiagnostics))
	}
	if len(legs) < gammaMinPricedLegs || len(gexLegs) < gammaMinGEXLegs {
		diagnostic := gammaSourceFailureDiagnostic(
			sym, spot, spotAt, dataType, picked, legs, stats.derivedIVs, legDiagnostics, collection.finish(time.Since(startWall)),
			params, startWall, now(),
		)
		return diagnostic, fmt.Errorf("zero-gamma: low usable leg count: %d priced legs/%d OI-weighted GEX legs; need at least %d/%d (%s)",
			len(legs), len(gexLegs), gammaMinPricedLegs, gammaMinGEXLegs, formatGammaLegDiagnostics(legDiagnostics))
	}

	// Each horizon runs its own sweep; the regime row uses their agreement or
	// divergence to surface horizon signal.
	zeroDTE, oneToSeven, term := partitionGammaLegs(gexLegs, spotAt)
	profile := sweepProfile(gexLegs, spot, params.SweepRangePct, skewByExpiry)
	zeroDTE.sweep(spot, params.SweepRangePct, skewByExpiry)
	oneToSeven.sweep(spot, params.SweepRangePct, skewByExpiry)
	term.sweep(spot, params.SweepRangePct, skewByExpiry)
	progress.Store(90)

	// 8. Zero crossings: combined + 0DTE + 1-7 + term.
	zg, gammaSign := findZeroCrossing(profile, spot)
	var gapPct *float64
	if zg != nil {
		v := (spot - *zg) / *zg * 100
		gapPct = &v
	}
	zeroDTE.findCrossing(spot)
	oneToSeven.findCrossing(spot)
	term.findCrossing(spot)

	// 9. Top strikes by magnitude.
	topStrikes := rankTopStrikesByAbsGEX(gexLegs, spot, topStrikesK, sym)

	// Coverage gate. A compute whose successful-leg fraction falls
	// below MinLegCoverageFraction is surfaced as an error so the
	// existing gammaErrorRetryTTL retry machinery applies — without
	// this, a single throttled fan-out at NY-session start poisons
	// the cache for the rest of the day (same shape as the v0.27.0
	// breadth poison-cache bug, mitigated for breadth at v0.27.3).
	if err := checkLegCoverage(len(legs), len(jobs), stats.throttled); err != nil {
		log.failuref(gammaAbortKey(sym), "gamma.abort reason=low_coverage landed=%d/%d elapsed=%s err=%v",
			len(legs), len(jobs), time.Since(startWall).Round(time.Millisecond), err)
		return nil, err
	}

	warnings := gammaCollectionWarnings(stats.throttled, legDiagnostics, strikeBudgetCapped, gridFallback, spotAt)
	warnings = append(warnings, gammaProfileWarnings(zg, zeroDTE, oneToSeven, term, skewFallbacks)...)

	derivedCount := stats.derivedIVs
	if derivedCount > 0 && derivedCount == len(legs) {
		// All legs used the BS-IV fallback — useful signal for the
		// renderer, since the resulting flip level reflects prior-
		// session prices rather than live model ticks.
		warnings = append(warnings, "all_iv_derived")
	}

	skewModel := ""
	if len(skewFitQuality) > 0 {
		skewModel = "sticky-moneyness-v1"
	}

	// Concentration ratio: share of the sign-agnostic |Γ|·OI sum parked
	// at the single largest strike. Zero-guard for the empty-table case
	// (every leg failed) and for a degenerate sum-of-zeros.
	var topConcentrationPct float64
	if len(topStrikes) > 0 && gammaTotalAbs > 0 {
		topConcentrationPct = topStrikes[0].AbsGEX / gammaTotalAbs * 100
	}

	res := &rpc.GammaZeroComputed{
		SpotUnderlying:          spot,
		SpotAt:                  spotAt,
		DataType:                dataType,
		ZeroGamma:               zg,
		GapPct:                  gapPct,
		GammaSign:               gammaSign,
		Profile:                 profile,
		ProfileMetrics:          gammaProfileMetrics(gexLegs, spot, skewByExpiry, profile),
		OptionSkews:             gammaOptionSkews(legs, spot),
		ProfileMetrics0DTE:      gammaProfileMetrics(zeroDTE.legs, spot, skewByExpiry, zeroDTE.profile),
		ProfileMetrics1to7:      gammaProfileMetrics(oneToSeven.legs, spot, skewByExpiry, oneToSeven.profile),
		ProfileMetricsTerm:      gammaProfileMetrics(term.legs, spot, skewByExpiry, term.profile),
		ZeroGamma0DTE:           zeroDTE.zeroGamma,
		Profile0DTE:             zeroDTE.profile,
		GammaSign0DTE:           zeroDTE.sign,
		LegCount0DTE:            len(zeroDTE.legs),
		ZeroGamma1to7:           oneToSeven.zeroGamma,
		Profile1to7:             oneToSeven.profile,
		GammaSign1to7:           oneToSeven.sign,
		LegCount1to7:            len(oneToSeven.legs),
		ZeroGammaTerm:           term.zeroGamma,
		ProfileTerm:             term.profile,
		GammaSignTerm:           term.sign,
		LegCountTerm:            len(term.legs),
		SkewModel:               skewModel,
		SkewFitQuality:          skewFitQuality,
		GammaTotalAbs:           gammaTotalAbs,
		GammaTotalAbsConvention: "sign-agnostic",
		TopStrikes:              topStrikes,
		TopConcentrationPct:     topConcentrationPct,
		SweepLowAbs:             spot * (1 - params.SweepRangePct),
		SweepHighAbs:            spot * (1 + params.SweepRangePct),
		Expirations:             pickedDatesFromPicked(picked),
		LegCount:                len(gexLegs),
		PricedLegCount:          len(legs),
		DerivedIVLegs:           derivedCount,
		ModelTickLegs:           stats.modelTickIVs,
		DerivedLiveMidLegs:      stats.derivedMidIVs,
		DerivedPrevCloseLegs:    stats.derivedCloseIVs,
		LegDiagnostics:          legDiagnostics,
		CollectionDiagnostics:   collection.finish(time.Since(startWall)),
		Warnings:                warnings,
		Params:                  params,
		Scope:                   strings.ToLower(sym),
		Source:                  fmt.Sprintf("computed from IBKR %s option chain", sym),
		Method:                  gammaMethodToken,
		MethodologyCitations:    gammaMethodologyCitations,
		AsOf:                    now(),
		DurationMS:              now().Sub(startWall).Milliseconds(),
	}
	progress.Store(100)
	zeroGammaStr := "—"
	if zg != nil {
		zeroGammaStr = fmt.Sprintf("%.2f", *zg)
	}
	log.recovered(gammaAbortKey(sym))
	log.Infof("gamma.done gex_legs=%d priced_legs=%d/%d model_tick_iv=%d derived_mid_iv=%d derived_close_iv=%d derived_iv=%d spot=%.2f zero_gamma=%s sign=%s elapsed=%s",
		len(gexLegs), len(legs), len(jobs), res.ModelTickLegs, res.DerivedLiveMidLegs, res.DerivedPrevCloseLegs, derivedCount, spot, zeroGammaStr, gammaSign,
		time.Since(startWall).Round(time.Millisecond))
	if err := validateGammaComputed(res); err != nil {
		return nil, err
	}
	saveGammaOIUpdates(oiStore, liveOIUpdates, log)
	return hydrateGammaComputed(res), nil
}

// gammaHorizon is one expiry horizon's legs with its own swept profile, zero
// crossing and sign.
type gammaHorizon struct {
	legs      []legData
	profile   []rpc.GammaProfilePoint
	zeroGamma *float64
	sign      string
}

// partitionGammaLegs splits the legs by horizon:
//
//	0DTE  DTE strictly inside one calendar day (the 09:30/16:00 settlement
//	      instant has not yet passed; buildPickedExpirations already filters
//	      past-settlement same-day listings).
//	1to7  0 < DTE ≤ 7 days (overnight through end-of-week).
//	term  DTE > 7 days (monthly OPEX and quarterly horizons).
func partitionGammaLegs(legs []legData, spotAt time.Time) (zeroDTE, oneToSeven, term gammaHorizon) {
	for _, l := range legs {
		calendarDTE, calendarOK := gammaCalendarDTE(l.expiryYMD, l.tradingClass, spotAt)
		switch {
		case calendarOK && calendarDTE <= 0:
			zeroDTE.legs = append(zeroDTE.legs, l)
		case calendarOK && calendarDTE <= 7:
			oneToSeven.legs = append(oneToSeven.legs, l)
		case calendarOK:
			term.legs = append(term.legs, l)
		case l.dte < zeroDTECutoffYears:
			zeroDTE.legs = append(zeroDTE.legs, l)
		case l.dte <= nearDTECutoffYears:
			oneToSeven.legs = append(oneToSeven.legs, l)
		default:
			term.legs = append(term.legs, l)
		}
	}
	return zeroDTE, oneToSeven, term
}

// sweep builds the horizon's gamma profile over the scenario spots.
func (h *gammaHorizon) sweep(spot, rangePct float64, skewByExpiry map[string]SkewCurve) {
	h.profile = sweepProfile(h.legs, spot, rangePct, skewByExpiry)
}

// findCrossing sets the horizon's zero crossing and sign. Without legs the
// sign is "no_data", so the consumer can distinguish "no crossing but the
// sweep had legs" (positive / negative) from "no legs to sweep".
func (h *gammaHorizon) findCrossing(spot float64) {
	h.zeroGamma, h.sign = findZeroCrossing(h.profile, spot)
	if len(h.legs) == 0 {
		h.sign = "no_data"
	}
}

// gammaCollectionWarnings names what limited the legs collected. "throttled"
// comes first because it explains why coverage is low, not the other way
// around.
func gammaCollectionWarnings(throttled bool, legDiagnostics *rpc.GammaLegDiagnostics, strikeBudgetCapped bool, gridFallback *expiryGridFallbackInfo, spotAt time.Time) []string {
	var warnings []string
	if throttled {
		warnings = append(warnings, "throttled")
	}
	if gammaOIMissingCount(legDiagnostics) > 0 {
		warnings = append(warnings, "oi_missing")
	}
	if strikeBudgetCapped {
		warnings = append(warnings, "strike_budget_capped")
	}
	if gridFallback != nil {
		// Provenance disclosure: legs were enumerated from a cached
		// expiry grid because the live secdef fetch failed. The legs
		// themselves still priced live — quality gates decide how much
		// the grid's age matters (gamma_quality.go, expiries_stale).
		warnings = append(warnings, fmt.Sprintf("expiries_stale:%dd", gridFallback.staleDays(spotAt)))
	}
	return warnings
}

// gammaProfileWarnings names what the swept profiles lack: a crossing in the
// window, legs in a horizon, or a skew curve of their own.
func gammaProfileWarnings(zeroGamma *float64, zeroDTE, oneToSeven, term gammaHorizon, skewFallbacks []string) []string {
	var warnings []string
	if zeroGamma == nil {
		warnings = append(warnings, "no_crossing_in_window")
	}
	if len(zeroDTE.legs) == 0 {
		warnings = append(warnings, "0dte_no_legs")
	}
	if len(oneToSeven.legs) == 0 {
		warnings = append(warnings, "1to7_no_legs")
	}
	if len(term.legs) == 0 {
		warnings = append(warnings, "term_no_legs")
	}
	// Surface per-expiry skew-fit fallbacks so a renderer can show
	// "skew curve fell back to sticky-IV for 20260620" rather than
	// silently using the legacy recipe for that expiry. Each fallback
	// class and expiry contributes one warning of the form
	// "skew_fallback:CLASS:YYYYMMDD".
	for _, expYMD := range skewFallbacks {
		warnings = append(warnings, "skew_fallback:"+expYMD)
	}
	return warnings
}

// buildSkewCurves groups legs by trading class and expiry
// (gammaSkewKey, "CLASS:YYYYMMDD"), fits a quadratic log-moneyness curve
// per group, and returns the three things the caller needs:
//
//   - skewByExpiry: per-key curve, including unfit ones (the sweep
//     checks gammaSkewCurvePositive before using a curve)
//   - skewFitQuality: per-key diagnostics (points, R², fitted range)
//     for the result envelope — only fitted keys appear here
//   - skewFallbacks: list of keys whose curve failed to fit or turned
//     non-positive and fell back to sticky-IV; surfaced as warnings on
//     the result
func buildSkewCurves(legs []legData, snapshotSpot float64) (map[string]SkewCurve, map[string]rpc.SkewFitInfo, []string) {
	byExpiry := map[string][]legData{}
	for _, l := range legs {
		byExpiry[gammaSkewKey(l)] = append(byExpiry[gammaSkewKey(l)], l)
	}
	curves := make(map[string]SkewCurve, len(byExpiry))
	quality := make(map[string]rpc.SkewFitInfo, len(byExpiry))
	var fallbacks []string
	// Stable iteration order so the warnings list is deterministic for
	// regression tests.
	expiryOrder := make([]string, 0, len(byExpiry))
	for k := range byExpiry {
		expiryOrder = append(expiryOrder, k)
	}
	sort.Strings(expiryOrder)
	for _, expYMD := range expiryOrder {
		expLegs := byExpiry[expYMD]
		curve := fitSkewCurve(expLegs, snapshotSpot)
		curve.ok = gammaSkewCurvePositive(curve)
		curves[expYMD] = curve
		if !curve.ok {
			fallbacks = append(fallbacks, expYMD)
			continue
		}
		r2, residualRMS := skewFitStats(curve, expLegs, snapshotSpot)
		quality[expYMD] = rpc.SkewFitInfo{
			Points:      curve.nPoints,
			RSquared:    r2,
			ResidualRMS: residualRMS,
			Range:       [2]float64{curve.mLo, curve.mHi},
		}
	}
	return curves, quality, fallbacks
}

// dteYears computes years-to-expiry from an option's YYYYMMDD expiry
// string under the correct settlement-instant for the option's trading
// class. SPX-class AM monthlies are keyed by the Thursday last-trade date
// and settle Friday 09:30 ET; SPXW weeklies, SPY, and equities expire at
// 16:00 ET (PM close). Empty tradingClass falls back to 16:00 ET —
// back-compat for the SPY-only path before the SPX coverage arc.
//
// Zero on parse failure or non-positive deltas — the compute's per-leg
// gate filters those out.
//
// Why this matters: an SPX-class third-Friday option at 10:00 ET on
// expiry day has already settled at 09:30; pricing it with 6.5 extra
// hours of TTE under the legacy 16:00 instant would over-state its
// gamma. The aggregate is dollar-significant — third-Friday SPX gamma
// dominates the day-of-expiry book.
func dteYears(expiryYMD, tradingClass string, now time.Time) float64 {
	loc := marketcal.NewYork()
	day, err := time.ParseInLocation("20060102", expiryYMD, loc)
	if err != nil {
		return 0
	}
	expWall := gammastore.ClassSettlementInstant(tradingClass, day.Year(), day.Month(), day.Day(), loc)
	delta := expWall.Sub(now.In(loc))
	if delta <= 0 {
		return 0
	}
	return delta.Hours() / (24 * 365.0)
}

func gammaCalendarDTE(expiryYMD, tradingClass string, now time.Time) (int, bool) {
	loc := marketcal.NewYork()
	day, err := time.ParseInLocation("20060102", expiryYMD, loc)
	if err != nil {
		return 0, false
	}
	nyNow := now.In(loc)
	today := time.Date(nyNow.Year(), nyNow.Month(), nyNow.Day(), 0, 0, 0, 0, loc)
	expiryDay := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	if strings.EqualFold(strings.TrimSpace(tradingClass), "SPX") {
		settlement := gammastore.ClassSettlementInstant(tradingClass, day.Year(), day.Month(), day.Day(), loc)
		settlementDay := time.Date(settlement.Year(), settlement.Month(), settlement.Day(), 0, 0, 0, 0, loc)
		if expiryDay.Before(today) && today.Equal(settlementDay) && nyNow.Before(settlement.Add(gammastore.ClassSettlementBuffer)) {
			return 0, true
		}
	}
	return int(expiryDay.Sub(today).Hours() / 24), true
}

// sweepProfile builds the (spot, signed_gex) sweep over [1−range,
// 1+range] × snapshotSpot in sweepPoints steps. Each scenario spot
// recomputes per-leg Γ via Black-Scholes.
//
// skewByExpiry maps each leg's expiryYMD to a fitted skew curve. For
// each leg in the inner loop the IV is looked up at the
// scenario-spot's moneyness (σ = curve.IVAtMoneyness(ln(K/S_scenario))),
// implementing the sticky-moneyness convention. When the curve for an
// expiry is unfit (fewer than 3 points or degenerate solve), the leg
// falls back to its captured IV — the v1 sticky-IV behaviour for that
// expiry only. Pass nil to disable skew lookups entirely (used by the
// fallback test path).
func sweepProfile(legs []legData, snapshotSpot, sweepRangePct float64, skewByExpiry map[string]SkewCurve) []rpc.GammaProfilePoint {
	return gammaSweep(legs, snapshotSpot, sweepRangePct, skewByExpiry)
}

// rankTopStrikesByAbsGEX returns the top-k legs ranked by sign-agnostic
// dollar gamma at the snapshot spot. Used by the renderer as the
// methodology-robust positioning view (independent of the Perfiliev
// sign assumption). The slice is sorted by AbsGEX descending.
//
// underlying is stamped onto each row's StrikeConcentration so the
// combined-scope merge (step 7) can keep SPY vs SPX rows
// distinguishable in the merged top-K table without re-deriving the
// information from the leg's tradingClass.
func rankTopStrikesByAbsGEX(legs []legData, spot float64, k int, underlying string) []rpc.StrikeConcentration {
	if k <= 0 || len(legs) == 0 {
		return nil
	}
	type ranked struct {
		row    rpc.StrikeConcentration
		absGEX float64
	}
	rows := make([]ranked, 0, len(legs))
	for _, l := range legs {
		v := gammastore.AbsGEX(l.gammaAtSnapshot, float64(l.oi), 100, spot)
		if v == 0 {
			// Skip legs where the gateway didn't deliver a gamma tick;
			// the BS-recomputed gamma in the sweep doesn't help here
			// because the concentration view is anchored on snapshot spot.
			continue
		}
		rows = append(rows, ranked{
			row: rpc.StrikeConcentration{
				Underlying:   underlying,
				TradingClass: l.tradingClass,
				Strike:       l.strike,
				Expiry:       l.expiryYMD[:4] + "-" + l.expiryYMD[4:6] + "-" + l.expiryYMD[6:8],
				Right:        l.right,
				AbsGEX:       v,
				OI:           l.oi,
			},
			absGEX: v,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].absGEX > rows[j].absGEX })
	if len(rows) > k {
		rows = rows[:k]
	}
	out := make([]rpc.StrikeConcentration, len(rows))
	for i, r := range rows {
		out[i] = r.row
	}
	return out
}

func prepareGEXLegs(legs []legData, spot float64) ([]legData, float64) {
	gexLegs := make([]legData, 0, len(legs))
	total := 0.0
	for _, l := range legs {
		l.gammaAtSnapshot = gammastore.BSGamma(spot, l.strike, l.dte, l.iv, 0, 0)
		v := gammastore.AbsGEX(l.gammaAtSnapshot, float64(l.oi), 100, spot)
		if v == 0 {
			continue
		}
		total += v
		gexLegs = append(gexLegs, l)
	}
	return gexLegs, total
}
