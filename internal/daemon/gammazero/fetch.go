// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// legFetcher abstracts the per-leg subscribe-collect-unsubscribe so
// tests can drive computeGammaZeroFor with a fake. The fetcher is
// expected to block for at most the budget the caller passes via ctx.
//
// snapshotSpot + snapshotAt are passed so the fetcher can compute a BS
// back-solve when the gateway doesn't deliver a model tick (the typical
// pre-market state). Both are captured by computeGammaZeroFor before
// the fan-out begins; the fetcher does NOT take its own spot snapshot.
// snapshotDataType binds the per-leg option-model observation to the spot
// clock. A delayed spot may consume only IBKR's delayed model tick 83.
//
// tradingClass is the option's listed class — load-bearing for SPX
// because the SPX-class AM-settled and SPXW-class PM-settled contracts
// share (expiry, strike, right) on third-Fridays. The fetcher passes it
// through to SubscribeOption so the cache lookup hits the right
// pre-warmed entry. For SPY-class single-class underlyings the field is
// just the symbol; empty falls back to underlying.
type legFetcher func(
	ctx context.Context,
	c *ibkrlib.Connector,
	underlying, tradingClass, expiryYMD string,
	strike float64,
	right string,
	snapshotSpot float64,
	snapshotAt time.Time,
	snapshotDataType string,
) legResult

// productionLegFetcher is the live-gateway implementation. It mirrors
// the data-collection pattern in the daemon's fillOptionLeg (the chain
// command's per-strike fill): subscribe the option, wait for the
// open-interest tick to land in the MarketData cache, then read the
// per-strike IV from OptionIV and the Greeks from OptionGreeks.
//
// Two-stage data collection:
//
//	Stage 1  — gateway model tick. Tick 21 (OPTION_COMPUTATION,
//	           tickType=13 live/frozen or 83 delayed) routes into
//	           optIV[key] / optGreeks[key];
//	           fastest path with the gateway's own σ. Verified to fire
//	           off-hours under the daemon's default MarketDataType=2 —
//	           same path the internal chain fetch relies on for ATM IV.
//	Stage 2  — BS-IV fallback. When the gateway never pushed a model
//	           tick, solve for σ via Newton-Raphson against the option's
//	           bid/ask mid or prior-session close (tick 9, always pushed
//	           on subscribe regardless of trading state). Gamma is then
//	           computed via gammastore.BSGamma using the derived σ.
//
// Open interest (ticks 27/28) is read opportunistically from the per-
// subscription cache at the end — never as a gate. Missing OI is
// unknown, not zero: the leg can enrich IV/skew fitting, but it is
// omitted from OI-weighted dealer GEX until an OI tick is observed.
// SPY OI may be absent outside regular option hours; SPX OI should be
// stable across session phases, so missing SPX OI is a data-quality
// finding rather than expected off-hours sparsity.
//
// Per-leg collection shares the existing 2.25 s model/OI budget. A valid
// model tick may arrive after 1.5 s even when OI arrived first; keep listening
// until both inputs land or their bounded collection window ends. Missing
// model ticks then fall through to Stage 2, which back-solves σ from prices.
func productionLegFetcher(
	ctx context.Context,
	c *ibkrlib.Connector,
	underlying, tradingClass, expiryYMD string,
	strike float64,
	right string,
	snapshotSpot float64,
	snapshotAt time.Time,
	snapshotDataType string,
) legResult {
	if c == nil {
		return legResult{Throttle: true}
	}
	key, releaseOption, err := c.HoldOption(ctx, underlying, tradingClass, expiryYMD, strike, right)
	if err != nil {
		// HoldOption's error path has two distinct shapes:
		//
		//   - "contract details unavailable for option …": the gateway
		//     responded definitively that no listed contract matches
		//     this (expiry, strike, right) triple. Common on
		//     multi-class chains where the secDefOptParams strike
		//     superset includes candidates that don't exist on every
		//     expiry. These aren't throttle signals.
		//
		//   - ErrContractDetailsTimeout / "timeout waiting for option
		//     contract details": the gateway didn't respond within the
		//     5 s budget. This IS the canonical throttle signal —
		//     reqContractDetails is queueing.
		//
		// An entitlement refusal is not a throttle signal either; every
		// other classified failure (pacing, farm, rejection) counts as one.
		failure := ClassifyLegFailure(err)
		throttle := failure != LegFailureContractMissing && failure != LegFailureEntitlement
		return legResult{Throttle: throttle, Failure: failure}
	}
	defer func() { _ = releaseOption() }()

	inputs, err := collectGammaOptionInputs(ctx, snapshotDataType, key, c.SubscriptionRejectCh(key), gammaOptionInputReader{
		model:  func() (float64, int, bool) { return c.OptionIVWithDataType(key) },
		greeks: func() (ibkrlib.Greeks, bool) { return c.OptionGreeks(key) },
		oi:     func() (int64, bool) { return optionOpenInterest(c, key) },
	})
	if err != nil {
		return legResult{Failure: ClassifyLegFailure(err)}
	}
	if inputs.OK {
		return inputs
	}
	if snapshotDataType == rpc.MarketDataDelayed {
		// A quote/previous-close inversion has no typed source clock. Using it
		// beside a delayed spot would recreate the exact mixed-time input this
		// fallback is designed to prevent, so delayed runs require tick 83.
		return legResult{Failure: LegFailureTimeout}
	}
	// Stage 2: BS-IV fallback when model tick never arrived.
	// Back-solve σ from the option's bid/ask mid or prior-session close.
	bid, ask, hasQuote := c.OptionQuoteBidAsk(key)
	var price float64
	var ivSource string
	if hasQuote && bid > 0 && ask > 0 {
		price = (bid + ask) / 2
		ivSource = gammaIVSourceLiveMid
	} else if px, ok := c.OptionPrevClose(key); ok && px > 0 {
		price = px
		ivSource = gammaIVSourcePrevClose
	}
	fallback := bsIVFallback(snapshotSpot, snapshotAt, expiryYMD, tradingClass, strike, right, inputs.OI, inputs.OIObserved, price, ivSource)
	if !fallback.OK {
		fallback.Failure = LegFailureTimeout
	}
	return fallback
}

func gammaOptionModelDataTypeCompatible(spotDataType string, optionDataType int) bool {
	switch spotDataType {
	case rpc.MarketDataDelayed:
		return optionDataType == ibkrlib.OptionModelDataTypeDelayed
	case "", rpc.MarketDataLive, rpc.MarketDataFrozen:
		return optionDataType != ibkrlib.OptionModelDataTypeDelayed
	default:
		return false
	}
}

// ClassifyLegFailure names what refused an option line: one of the LegFailure
// values, or a farm fault or another rejection. Empty for a nil error.
func ClassifyLegFailure(err error) string {
	if err == nil {
		return ""
	}
	if rej, ok := errors.AsType[*ibkrpoll.SubscriptionRejectedError](err); ok {
		return classifyGammaRejectionCode(rej.Rejection.Code, rej.Rejection.Message)
	}
	if rejection, ok := errors.AsType[*ibkrlib.ContractDetailsRequestError](err); ok {
		return classifyGammaRejectionCode(rejection.Code, "")
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "contract details unavailable"), strings.Contains(msg, "no security definition"):
		return LegFailureContractMissing
	case strings.Contains(msg, "returned zero contract details"):
		return LegFailureContractMissing
	case strings.Contains(msg, "354"), strings.Contains(msg, "entitlement"), strings.Contains(msg, "not subscribed"):
		return LegFailureEntitlement
	case strings.Contains(msg, "pacing"), strings.Contains(msg, "rate"):
		return LegFailurePacing
	case strings.Contains(msg, "farm"):
		return legFailureFarm
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return LegFailureTimeout
	default:
		return legFailureSubscriptionRejected
	}
}

func classifyGammaRejectionCode(code int, message string) string {
	msg := strings.ToLower(message)
	switch code {
	case 200, 320, 321, 322:
		return LegFailureContractMissing
	case 354, 10197:
		return LegFailureEntitlement
	}
	switch {
	case strings.Contains(msg, "pacing"), strings.Contains(msg, "rate"):
		return LegFailurePacing
	case strings.Contains(msg, "farm"):
		return legFailureFarm
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return LegFailureTimeout
	default:
		return legFailureSubscriptionRejected
	}
}

func optionOpenInterest(c *ibkrlib.Connector, key string) (int64, bool) {
	if c == nil || key == "" {
		return 0, false
	}
	if d, ok := c.MarketDataSnapshot()[key]; ok {
		return d.OpenInt, d.OpenIntObserved
	}
	return 0, false
}

// bsIVFallback assembles a leg result from Black-Scholes back-solving when
// the gateway didn't deliver a model-computation tick. Inputs: pre-fetched
// OI and the best-available option price (bid/ask mid OR prior-session
// close — the caller selects). Returns an empty legResult on any refusal
// (degenerate DTE, dead price, solver bounds violation).
//
// Extracted from productionLegFetcher so the BS-solve composition can be
// tested without a live gateway — productionLegFetcher's SubscribeOption +
// poll path requires a real connection, but bsIVFallback is pure
// composition: optionPriceForBSIV is the only connector read it depends
// on, and that's done by the caller. Tests drive bsIVFallback directly
// with canned (spot, strike, dte, oi, price) tuples.
//
// tradingClass plumbs through so the BS-IV fallback uses the same
// settlement instant as the live-tick path — an SPX-class AM-monthly
// solving from yesterday's close at 14:00 ET on expiry day must use
// the 09:30 ET instant (already past) and yield dte=0, not over-state
// gamma against a 16:00 instant that doesn't apply to this class.
func bsIVFallback(snapshotSpot float64, snapshotAt time.Time, expiryYMD, tradingClass string, strike float64, right string, oi int64, oiObserved bool, price float64, ivSource string) legResult {
	dte := dteYears(expiryYMD, tradingClass, snapshotAt)
	if dte <= 0 || price <= 0 {
		return legResult{}
	}
	iv := gammastore.BSImpliedVolatility(price, snapshotSpot, strike, dte, 0, 0, right == "C")
	if iv <= 0 {
		return legResult{}
	}
	if ivSource == "" {
		ivSource = gammaIVSourcePrevClose
	}
	gamma := gammastore.BSGamma(snapshotSpot, strike, dte, iv, 0, 0)
	return legResult{OI: oi, OIObserved: oiObserved, IV: iv, Gamma: gamma, IVDerived: true, IVSource: ivSource, OK: true}
}

func gammaIVSource(r legResult) string {
	switch r.IVSource {
	case gammaIVSourceModelTick, gammaIVSourceLiveMid, gammaIVSourcePrevClose:
		return r.IVSource
	}
	if r.IVDerived {
		return gammaIVSourcePrevClose
	}
	return gammaIVSourceModelTick
}

func countGammaIVSources(legs []legData) (modelTick, derivedMid, derivedClose int) {
	for _, leg := range legs {
		switch leg.ivSource {
		case gammaIVSourceLiveMid:
			derivedMid++
		case gammaIVSourcePrevClose:
			derivedClose++
		default:
			modelTick++
		}
	}
	return modelTick, derivedMid, derivedClose
}

// gammaComputeSpot is the spot the compute is anchored on, with its data type.
// 23/5 mixed-mark policy:
// when a forced gamma run executes while the US options session is shut,
// prefer the last options-session spot held by Canary so spot and frozen
// closed-session volatilities align to the same session.
func gammaComputeSpot(ctx context.Context, c *ibkrlib.Connector, sym string, startWall time.Time) (float64, string, error) {
	var spot float64
	var dataType string
	var spotErr error
	if !marketcal.USOptionsOpen(startWall) {
		if closedSpot := gammaClosedSessionSpotFromContext(ctx); closedSpot > 0 {
			spot = closedSpot
			dataType = "frozen"
		}
	}
	if spot <= 0 {
		spot, dataType, spotErr = snapshotUnderlyingForGamma(ctx, c, sym, 5*time.Second)
	}
	if spot <= 0 {
		return 0, "", gammaSpotUnavailableError(sym, spotErr)
	}
	if !isAcceptableDataType(dataType) {
		return 0, "", fmt.Errorf("zero-gamma: %s spot is %s; refusing to compute on stale data", sym, dataType)
	}
	return spot, dataType, nil
}

// saveGammaOIUpdates persists the live open interest a compute landed. It runs
// only after the compute is accepted: a rejected low-coverage or no-GEX
// refresh must not mutate the carried-forward OI state.
func saveGammaOIUpdates(oiStore *gammastore.OpenInterestStore, liveOIUpdates map[string]gammastore.OIRecord, log gammaLogf) {
	if len(liveOIUpdates) == 0 || oiStore == nil {
		return
	}
	if err := oiStore.SaveMerged(liveOIUpdates); err != nil {
		log.Warnf("gamma.oi_store.save live_updates=%d err=%v", len(liveOIUpdates), err)
	} else {
		log.Infof("gamma.oi_store.save live_updates=%d", len(liveOIUpdates))
	}
}

// gammaAbortKey names an underlying's compute-abort failure streak.
func gammaAbortKey(sym string) string { return "gamma.abort underlying=" + sym }

// logGammaPrewarmOutcome writes one class's prewarm verdict: a failure of the
// class's streak with every failed expiry folded into one line, or the end
// of that streak.
func logGammaPrewarmOutcome(log gammaLogf, class string, failedExpiries []string, total int, firstErr error) {
	streak := "gamma.prewarm class=" + class
	if len(failedExpiries) == 0 {
		log.recovered(streak)
		return
	}
	log.failuref(streak, "gamma.prewarm class=%s failed=%d/%d expiries=%s err=%v",
		class, len(failedExpiries), total, strings.Join(failedExpiries, ","), firstErr)
}

// prewarmGammaContracts bulk-prewarms option contracts for the picked
// expirations, then filters jobs down to the contracts the gateway actually
// lists. The prewarm is the load-bearing optimization: without it, each of
// the ~1600 legs would independently pay a reqContractDetails round-trip
// with up-to-4-exchange retry loop, which the IBKR per-account throttle
// caps at ~50 attempts before aborting the whole fan-out. The bulk prewarm
// issues one partial-Contract reqContractDetails per expiration (no Strike,
// no Right) and the gateway streams every listed strike × C/P back in one
// burst — same primitive TWS uses internally to populate a chain instantly.
// Round-trip count drops from ~1600 to len(picked) (~6).
//
// TradingClass is load-bearing: omitting it interleaves multi-class
// listings (SPY+SPYW, SPX+SPXW) and cache entries shadow each other.
// SPY+weeklies all share class "SPY"; SPX has two distinct classes
// (SPX-AM + SPXW-PM) which require independent prewarm passes.
//
// Errors per expiry are localised — one timed-out expiry doesn't fail the
// others, and the per-leg fetcher still has its own resolveOptionContract
// fallback for cache misses. The prewarm is a fast path, not a hard
// dependency.
func prewarmGammaContracts(
	ctx context.Context,
	c *ibkrlib.Connector,
	sym string,
	picked []pickedExpiration,
	jobs []gammaLegSpec,
	collection *gammaCollectionDiagnostics,
	log gammaLogf,
	now func() time.Time,
) ([]gammaLegSpec, error) {
	expsByClass := map[string][]string{}
	for _, p := range picked {
		expsByClass[p.tradingClass] = append(expsByClass[p.tradingClass], p.expiryYMD)
	}
	prewarmStart := now()
	prewarmTotal := 0
	prewarmComplete := make(map[string]bool, len(picked))
	prewarmBlocksFallback := make(map[string]bool, len(picked))
	for class, ymds := range expsByClass {
		prewarmResults := c.PrewarmOptionChain(ctx, sym, ymds, class, 30*time.Second)
		// Failed expiries fold into one line per class; each keeps its own
		// detail at debug.
		var failedExpiries []string
		var firstErr error
		for _, r := range prewarmResults {
			key := gammaPrewarmKey(class, r.Expiry)
			prewarmComplete[key] = r.Err == nil && r.Dropped == 0
			prewarmBlocksFallback[key] = r.Dropped > 0 || PrewarmFailureBlocksFallback(r.Err)
			collection.notePrewarm(class, r.Expiry, r.Listed, r.Dropped, r.Err)
			if r.Err != nil {
				log.Debugf("gamma.prewarm class=%s expiry=%s listed=%d cached=%d dropped=%d elapsed=%s err=%v",
					class, r.Expiry, r.Listed, r.Cached, r.Dropped, r.Elapsed.Round(time.Millisecond), r.Err)
				failedExpiries = append(failedExpiries, r.Expiry)
				if firstErr == nil {
					firstErr = r.Err
				}
				continue
			}
			if r.Dropped > 0 {
				log.Debugf("gamma.prewarm class=%s expiry=%s listed=%d cached=%d dropped=%d elapsed=%s err=contract details truncated",
					class, r.Expiry, r.Listed, r.Cached, r.Dropped, r.Elapsed.Round(time.Millisecond))
				failedExpiries = append(failedExpiries, r.Expiry)
				if firstErr == nil {
					firstErr = errors.New("contract details truncated")
				}
				continue
			}
			log.Infof("gamma.prewarm class=%s expiry=%s listed=%d cached=%d dropped=%d elapsed=%s",
				class, r.Expiry, r.Listed, r.Cached, r.Dropped, r.Elapsed.Round(time.Millisecond))
			prewarmTotal += r.Listed
		}
		logGammaPrewarmOutcome(log, class, failedExpiries, len(prewarmResults), firstErr)
	}
	log.Infof("gamma.prewarm.done total_listed=%d wall_clock=%s",
		prewarmTotal, time.Since(prewarmStart).Round(time.Millisecond))

	// Filter jobs to only those whose (symbol, expiry, strike, right)
	// is cached. secDefOptParams returns a SUPERSET of strikes across
	// exchanges, so the original enumeration includes strikes that
	// don't exist as listed contracts on every expiry. Those cache
	// misses would force the per-leg fetcher to call
	// resolveOptionContract → fetchOptionContractDetail, which under
	// burst load times out at 5s × 4-exchange-attempts and counts as
	// Throttle=true. Even 5% of such failures trip the throttle-abort
	// detector and kill the fan-out before legitimate legs complete.
	//
	// A complete prewarm response IS the gateway's authoritative list of
	// listed contracts; if a strike isn't in the cache after it, no
	// contract exists for it on this expiry. Skip those jobs. After an
	// incomplete prewarm an uncached job is kept for the per-leg resolver
	// unless the prewarm failure class blocks that fallback
	// (keepGammaJobAfterPrewarm).
	beforeFilter := len(jobs)
	filteredJobs := jobs[:0]
	incompletePrewarmKept := 0
	for _, j := range jobs {
		prewarmKey := gammaPrewarmKey(j.tradingClass, j.expiryYMD)
		complete := prewarmComplete[prewarmKey]
		cached := c.IsOptionContractCached(sym, j.tradingClass, j.expiryYMD, j.strike, j.right)
		if keepGammaJobAfterPrewarm(complete, cached, prewarmBlocksFallback[prewarmKey]) {
			filteredJobs = append(filteredJobs, j)
			collection.noteRequested(j)
			if !complete {
				incompletePrewarmKept++
			}
		} else {
			collection.noteFailure(j, LegFailureContractMissing)
		}
	}
	jobs = filteredJobs
	if len(jobs) < beforeFilter {
		log.Infof("gamma.filter dropped=%d kept_incomplete_prewarm=%d from=%d to=%d (strikes not in complete prewarm cache)",
			beforeFilter-len(jobs), incompletePrewarmKept, beforeFilter, len(jobs))
	}
	if len(jobs) == 0 {
		return nil, fmt.Errorf("zero-gamma: no cached option contracts after prewarm (prewarm landed %d total)",
			prewarmTotal)
	}
	return jobs, nil
}

// errGammaBackendLinkDown fails a compute while TWS reports its upstream IBKR
// link lost (1100). Option requests sent then are never registered by the
// backend, so every leg's teardown cancel draws IBKR 300 ("Can't find EId")
// and no leg can price. It wraps ErrIBKRUnavailable: the outage is a broker
// availability gap, not a data verdict on the chain.
var errGammaBackendLinkDown = fmt.Errorf("zero-gamma: TWS lost its IBKR backend link; option fan-out paused until the 1101/1102 restore: %w", ibkrlib.ErrIBKRUnavailable)

// gammaBackendLinkDown reads the connector's backend-link latch. Nil-safe.
func gammaBackendLinkDown(c *ibkrlib.Connector) bool {
	return c != nil && c.BackendLink().Down
}

// gammaFanoutStats carries the fan-out's aggregate counters into the result
// assembly: the throttle verdict feeds the coverage gate and warnings, the
// IV-source counts feed the result's provenance fields and the failure
// diagnostics.
type gammaFanoutStats struct {
	throttled       bool
	derivedIVs      int
	modelTickIVs    int
	derivedMidIVs   int
	derivedCloseIVs int
}

// gammaLegFanout is stage 5 of computeGammaZeroFor: fan the filtered jobs
// out over the worker pool and aggregate priced legs. It owns the fan-out's
// abort machinery (early-abort watchdog, throttle detector) and the
// shared-slice mutex; everything it learns leaves through run's return
// values so the caller's assembly stages stay lock-free.
type gammaLegFanout struct {
	c          *ibkrlib.Connector
	sym        string
	spot       float64
	spotAt     time.Time
	dataType   string
	fetch      legFetcher
	workers    int
	progress   *atomic.Int32
	collection *gammaCollectionDiagnostics
	oiState    map[string]gammastore.OIRecord
	startWall  time.Time
	log        gammaLogf
	// linkDown reports TWS's upstream IBKR link latch (1100 until 1101/1102).
	// Checked before every leg: the compute captured its connector at kick
	// time, so the scheduler's per-tick guard cannot stop a fan-out already
	// in flight. Nil means never down.
	linkDown func() bool
	// stopping reports daemon shutdown: the server context every compute
	// derives from is done. A fan-out it cancels was abandoned, not failed;
	// one cancelled by a forced recompute alone still warns. Nil means the
	// daemon is never stopping.
	stopping func() bool
}

func (f *gammaLegFanout) run(ctx context.Context, jobs []gammaLegSpec) ([]legData, map[string]gammastore.OIRecord, gammaFanoutStats, error) {
	// Mutex around the shared aggregation slice and live-OI map; the
	// contention is bounded at one append per completed leg (cheap
	// relative to the per-leg roundtrip).
	var (
		legs            []legData
		mu              sync.Mutex
		done            atomic.Int32
		noContract      atomic.Int32
		derivedIVs      atomic.Int32
		modelTickIVs    atomic.Int32
		derivedMidIVs   atomic.Int32
		derivedCloseIVs atomic.Int32
		throttledAbort  atomic.Bool
		earlyAbort      atomic.Bool
		backendAbort    atomic.Bool
		total           = int32(len(jobs))
	)
	liveOIUpdates := map[string]gammastore.OIRecord{}

	// Early-abort watchdog. After earlyAbortAfter elapses, if zero legs
	// have landed in the aggregator, the gateway is not delivering the
	// ticks we need (entitlement gap, model-computation queue idle,
	// session-boundary feed pause, …). Aborting fast surfaces a precise
	// error rather than running the full fan-out against a feed that
	// won't produce. With the per-leg collection budget of
	// gammaOptionInputBudget (2.25 s) and 4 workers, healthy runs see
	// their first usable leg in <2 s; 30 s of silence is the right
	// threshold.
	abortTimer := time.AfterFunc(earlyAbortAfter, func() {
		mu.Lock()
		landed := len(legs)
		mu.Unlock()
		if landed == 0 {
			earlyAbort.Store(true)
		}
	})
	defer abortTimer.Stop()

	ibkrpoll.RunBounded(jobs, f.workers, func(j gammaLegSpec) {
		if ctx.Err() != nil || throttledAbort.Load() || earlyAbort.Load() || backendAbort.Load() {
			return
		}
		if f.linkDown != nil && f.linkDown() {
			backendAbort.Store(true)
			return
		}
		r := f.fetch(ctx, f.c, f.sym, j.tradingClass, j.expiryYMD, j.strike, j.right, f.spot, f.spotAt, f.dataType)
		// Always increment the progress counter — failed legs still
		// represent work attempted. 10 % is consumed by spot+expiries
		// stages above; the fan-out scales linearly from 10 → 85.
		d := done.Add(1)
		if r.Throttle {
			nc := noContract.Add(1)
			if throttleDetected(d, nc) {
				throttledAbort.Store(true)
			}
		}
		if total > 0 {
			f.progress.Store(10 + int32(75*float64(d)/float64(total)))
		}
		if !r.OK {
			f.collection.noteFailure(j, r.Failure)
			return
		}
		dte := dteYears(j.expiryYMD, j.tradingClass, f.spotAt)
		if dte <= 0 || r.IV <= 0 {
			// Belt-and-suspenders: skip legs whose DTE/IV degenerate
			// after fetch (in flight expiry rollover, or a partial OI
			// tick that snuck past the fetcher's gate).
			f.collection.noteFailure(j, LegFailureTimeout)
			return
		}
		ivSource := gammaIVSource(r)
		switch ivSource {
		case gammaIVSourceLiveMid:
			derivedIVs.Add(1)
			derivedMidIVs.Add(1)
		case gammaIVSourcePrevClose:
			derivedIVs.Add(1)
			derivedCloseIVs.Add(1)
		default:
			modelTickIVs.Add(1)
		}
		oi, oiObserved, oiLive, oiCarried, oiObservedAt := gammaOIForLegResult(
			f.sym, j.tradingClass, j.expiryYMD, j.strike, j.right, r, f.oiState, f.spotAt)
		if oiLive {
			key := gammastore.OIKey(f.sym, j.tradingClass, j.expiryYMD, j.strike, j.right)
			mu.Lock()
			liveOIUpdates[key] = gammastore.OIRecordForLeg(f.sym, j.tradingClass, j.expiryYMD, j.strike, j.right, oi, oiObservedAt)
			mu.Unlock()
		}
		f.collection.notePriced(j, ivSource, oi, oiObserved, oiLive, oiCarried, oiObservedAt)
		mu.Lock()
		legs = append(legs, legData{
			expiryYMD:       j.expiryYMD,
			dte:             dte,
			strike:          j.strike,
			right:           j.right,
			tradingClass:    j.tradingClass,
			isCall:          j.right == "C",
			iv:              r.IV,
			ivSource:        ivSource,
			oi:              oi,
			oiObserved:      oiObserved,
			oiLive:          oiLive,
			oiCarried:       oiCarried,
			oiObservedAt:    oiObservedAt,
			gammaAtSnapshot: r.Gamma,
		})
		mu.Unlock()
	})

	stats := gammaFanoutStats{
		throttled:       throttledAbort.Load(),
		derivedIVs:      int(derivedIVs.Load()),
		modelTickIVs:    int(modelTickIVs.Load()),
		derivedMidIVs:   int(derivedMidIVs.Load()),
		derivedCloseIVs: int(derivedCloseIVs.Load()),
	}
	fanoutElapsed := time.Since(f.startWall).Round(time.Millisecond)
	if ctx.Err() != nil {
		abort := f.log.Warnf
		if f.stopping != nil && f.stopping() {
			abort = f.log.Infof
		}
		abort("gamma.abort reason=ctx_cancelled landed=%d/%d elapsed=%s err=%v",
			len(legs), len(jobs), fanoutElapsed, ctx.Err())
		return nil, nil, stats, ctx.Err()
	}
	if backendAbort.Load() {
		// Legs landed before the loss are a partial, pre-outage slice; the
		// next scheduler tick after the restore recomputes from scratch.
		f.log.failuref(gammaAbortKey(f.sym), "gamma.abort reason=backend_link_down landed=%d/%d done=%d elapsed=%s",
			len(legs), len(jobs), done.Load(), fanoutElapsed)
		return nil, nil, stats, errGammaBackendLinkDown
	}
	if len(legs) == 0 {
		switch {
		case earlyAbort.Load():
			f.log.failuref(gammaAbortKey(f.sym), "gamma.abort reason=early_abort landed=%d/%d elapsed=%s no_contract=%d",
				len(legs), len(jobs), fanoutElapsed, noContract.Load())
			// Both the model-tick path AND the BS-IV fallback failed
			// to produce a single usable leg in 30 s. With the v0.26.0
			// BS-IV fallback the pre-market case is supposed to
			// recover; if we land here it usually means the gateway
			// dropped model/price ticks entirely (entitlement gap,
			// feed-farm outage, or session-boundary pause).
			return nil, nil, stats, fmt.Errorf("zero-gamma: no option data landed in first %ds (neither model ticks nor prior-session prices for BS-IV fallback). Check gateway entitlement and farm-connection notices in the daemon log",
				int(earlyAbortAfter.Seconds()))
		case throttledAbort.Load():
			f.log.failuref(gammaAbortKey(f.sym), "gamma.abort reason=throttled landed=%d/%d elapsed=%s no_contract=%d",
				len(legs), len(jobs), fanoutElapsed, noContract.Load())
			return nil, nil, stats, fmt.Errorf("zero-gamma: gateway throttled (%d of %d first-wave legs failed contract resolution); aborted to avoid compounding rate-limit pressure",
				noContract.Load(), done.Load())
		default:
			f.log.failuref(gammaAbortKey(f.sym), "gamma.abort reason=no_legs landed=%d/%d elapsed=%s",
				len(legs), len(jobs), fanoutElapsed)
			return nil, nil, stats, fmt.Errorf("zero-gamma: all %d legs failed to return usable IV/pricing", len(jobs))
		}
	}
	f.log.Infof("gamma.fanout.done landed=%d/%d model_tick_iv=%d derived_mid_iv=%d derived_close_iv=%d derived_iv=%d elapsed=%s",
		len(legs), len(jobs), stats.modelTickIVs, stats.derivedMidIVs, stats.derivedCloseIVs, stats.derivedIVs, fanoutElapsed)
	return legs, liveOIUpdates, stats, nil
}

func gammaSourceFailureDiagnostic(
	sym string,
	spot float64,
	spotAt time.Time,
	dataType string,
	picked []pickedExpiration,
	legs []legData,
	derivedIVs int,
	legDiagnostics *rpc.GammaLegDiagnostics,
	collection []rpc.GammaCollectionDiagnostic,
	params rpc.GammaZeroParams,
	startWall time.Time,
	asOf time.Time,
) *rpc.GammaZeroComputed {
	warnings := []string{"oi_missing"}
	if derivedIVs > 0 && derivedIVs == len(legs) {
		warnings = append(warnings, "all_iv_derived")
	}
	modelTickIVs, derivedMidIVs, derivedCloseIVs := countGammaIVSources(legs)
	out := &rpc.GammaZeroComputed{
		SpotUnderlying:        spot,
		SpotAt:                spotAt,
		DataType:              dataType,
		GammaSign:             "no_data",
		GammaSign0DTE:         "no_data",
		GammaSign1to7:         "no_data",
		GammaSignTerm:         "no_data",
		GammaTotalAbs:         0,
		SweepLowAbs:           spot * (1 - params.SweepRangePct),
		SweepHighAbs:          spot * (1 + params.SweepRangePct),
		Expirations:           pickedDatesFromPicked(picked),
		LegCount:              0,
		PricedLegCount:        len(legs),
		DerivedIVLegs:         derivedIVs,
		ModelTickLegs:         modelTickIVs,
		DerivedLiveMidLegs:    derivedMidIVs,
		DerivedPrevCloseLegs:  derivedCloseIVs,
		LegDiagnostics:        legDiagnostics,
		CollectionDiagnostics: collection,
		Warnings:              warnings,
		Params:                params,
		Scope:                 strings.ToLower(sym),
		Source:                fmt.Sprintf("computed from IBKR %s option chain", sym),
		Method:                gammaMethodToken,
		MethodologyCitations:  gammaMethodologyCitations,
		AsOf:                  asOf,
		DurationMS:            asOf.Sub(startWall).Milliseconds(),
	}
	return hydrateGammaComputed(out)
}

// snapshotUnderlyingForGamma polls the connector's market-data cache for
// the underlying spot. Spot picks last → mid → bid → ask → mark
// (gammaSpotFromQuote). Mark (tick 37) covers most off-hours frozen states;
// the close tick is never a spot, so a quote with no current price returns
// zero and the caller refuses the phase.
//
// Caller MUST hold an active market-data subscription for sym for the
// duration of this call AND for the lifetime of the option fan-out that
// follows. IBKR requires the underlying to be subscribed for the model
// engine to push OPTION_COMPUTATION (msg 21) ticks on the OPT
// subscriptions — without a held underlying the gateway suppresses the
// IV/Greeks tick stream and the leg fan-out lands ~0% useful data.
// Acquire via Deps.HoldUnderlying at the call site so refcounting is honest
// and the briefSnapshotFull subscribe/unsubscribe race that previously
// tore the line down mid-fan-out is structurally excluded.
//
// pollErr is the poll's own reason for stopping and is only meaningful
// when spot is 0 — a close-only tick satisfies the caller while the
// predicate never fires, so a usable spot can accompany a deadline error.
func snapshotUnderlyingForGamma(ctx context.Context, c *ibkrlib.Connector, sym string, timeout time.Duration) (spot float64, dataType string, pollErr error) {
	if c == nil {
		return 0, "", ibkrlib.ErrIBKRUnavailable
	}
	sym = normSym(sym)
	var quote ibkrlib.MarketData
	pollErr = ibkrpoll.MarketData(ctx, c, sym, time.Now().Add(timeout), func(d *ibkrlib.MarketData) bool {
		quote = *d
		if dataType == "" && gammaSpotFromQuote(quote) > 0 {
			dataType = ibkrpoll.DataTypeName(c.MarketDataTypeForSymbol(sym))
		}
		return d.Bid > 0 || d.Ask > 0 || d.Last > 0 || d.MarkPrice > 0
	})
	spot = gammaSpotFromQuote(quote)
	if dataType == "" && spot > 0 {
		dataType = "live"
	}
	return spot, dataType, pollErr
}

// gammaSpotFromQuote picks the underlying price the gamma profile is anchored
// on: last, then the mid, then one side, then the broker's mark. The close
// tick is never a spot: it is the previous regular session's close, a full
// session old in the minutes after the bell, and a profile anchored on it is
// kept as the closed-session reading until the next open. With no current
// price the result is zero and the caller refuses the phase.
func gammaSpotFromQuote(d ibkrlib.MarketData) float64 {
	switch {
	case d.Last > 0:
		return d.Last
	case d.Bid > 0 && d.Ask > 0:
		return (d.Bid + d.Ask) / 2
	case d.Bid > 0:
		return d.Bid
	case d.Ask > 0:
		return d.Ask
	case d.MarkPrice > 0:
		return d.MarkPrice
	}
	return 0
}

type gammaClosedSessionSpotKey struct{}

func withGammaClosedSessionSpot(ctx context.Context, spot float64) context.Context {
	if spot <= 0 {
		return ctx
	}
	return context.WithValue(ctx, gammaClosedSessionSpotKey{}, spot)
}

func gammaClosedSessionSpotFromContext(ctx context.Context) float64 {
	if ctx == nil {
		return 0
	}
	if spot, ok := ctx.Value(gammaClosedSessionSpotKey{}).(float64); ok && spot > 0 {
		return spot
	}
	return 0
}

type gammaSpotError struct {
	message string
	code    int
	cause   error
}

func (e *gammaSpotError) Error() string { return e.message }
func (e *gammaSpotError) Unwrap() error { return e.cause }

// gammaSpotUnavailableError explains why the underlying spot step found no
// usable price. The generic "no live tick" wording is true of a budget
// timeout and equally true of an account that is simply not subscribed to
// the index — and only the second one is the user's to fix. ibkrpoll.MarketData
// already aborts within milliseconds on a terminal gateway rejection
// (200/321/354/10197), so when that is what happened the code belongs in
// the phase error instead of being discarded.
//
// The broker's rejection text is deliberately not interpolated: it is
// untrusted free text that would reach both the wire error and
// summarizeGammaPhaseFailure, whose digit matching a foreign message could
// silently retarget. The typed code carries the meaning on its own.
func gammaSpotUnavailableError(sym string, pollErr error) error {
	if rejected, ok := errors.AsType[*ibkrpoll.SubscriptionRejectedError](pollErr); ok {
		// 354 — "Requested market data is not subscribed", the one
		// terminal code the account holder can act on directly.
		if rejected.Rejection.Code == 354 {
			return &gammaSpotError{
				message: fmt.Sprintf("zero-gamma: no %s spot available: this account is not subscribed to %s market data (IBKR 354)", sym, sym),
				code:    354,
			}
		}
		return &gammaSpotError{
			message: fmt.Sprintf("zero-gamma: no %s spot available: gateway rejected the %s market-data subscription (IBKR %d)", sym, sym, rejected.Rejection.Code),
			code:    rejected.Rejection.Code,
		}
	}
	if absent, ok := errors.AsType[*ibkrlib.MarketDataAbsenceError](pollErr); ok {
		return &gammaSpotError{
			message: fmt.Sprintf("zero-gamma: no %s spot available: %s", sym, absent),
			code:    absent.Code,
			cause:   absent,
		}
	}
	return &gammaSpotError{message: fmt.Sprintf("zero-gamma: no %s spot available (gateway returned no live tick)", sym)}
}

// throttleDetected reports whether the fan-out's observed
// contract-resolve failure ratio is high enough to abort. Pure helper
// so the threshold and sample-size policy can be unit-tested without
// driving the full compute pipeline.
//
// Returns false until we have at least throttleSampleSize completions
// — the ratio is meaningless on tiny samples and would cause spurious
// aborts on routine startup variance.
func throttleDetected(done, noContract int32) bool {
	if done < throttleSampleSize {
		return false
	}
	return float64(noContract)/float64(done) > throttleAbortPct
}

// isAcceptableDataType reports whether the gateway's per-reqID feed
// state is acceptable for the zero-gamma compute.
//
// Accepted:
//   - "live" — real-time ticks; obvious choice.
//   - "frozen" — IBKR's term for the last live tick captured before
//     a session boundary or feed pause. For SPX this is typically
//     yesterday's regular-session close. The spec explicitly says
//     a daily refresh is sufficient, and frozen is exactly that:
//     the official anchor for an end-of-day-style compute, just
//     labelled honestly. Renderers can dim the headline by reading
//     `data_type=frozen` from the result envelope.
//   - "" — no marketDataType notice has arrived yet (typical in the
//     first few hundred ms of a fresh subscription). Treated as
//     live per rpc.IsLiveDataType convention.
//   - "delayed" — only when the production leg fetcher can bind every
//     option IV to IBKR's delayed model-computation tick 83. The source is
//     15-20 minutes old but clock-aligned end to end and labeled on the
//     result; that is inside gamma's one-hour RTH rankability horizon.
//
// Rejected:
//   - "delayed-frozen" — the prior close, not the RTH delayed stream.
//   - Anything else (unexpected value) — stale-by-default.
func isAcceptableDataType(dt string) bool {
	switch dt {
	case "", rpc.MarketDataLive, rpc.MarketDataFrozen, rpc.MarketDataDelayed:
		return true
	default:
		return false
	}
}

func loadGammaOIStateForCompute(store *gammastore.OpenInterestStore) (map[string]gammastore.OIRecord, error) {
	if store == nil {
		return nil, nil
	}
	state, err := store.Load()
	if err != nil {
		return nil, err
	}
	return state, nil
}

func gammaOIForLegResult(
	underlying, tradingClass, expiryYMD string,
	strike float64,
	right string,
	result legResult,
	state map[string]gammastore.OIRecord,
	now time.Time,
) (oi int64, observed, live, carried bool, observedAt time.Time) {
	if result.OIObserved {
		return result.OI, true, true, false, now
	}
	if len(state) == 0 {
		return 0, false, false, false, time.Time{}
	}
	key := gammastore.OIKey(underlying, tradingClass, expiryYMD, strike, right)
	rec, ok := state[key]
	if !ok || !gammastore.ValidCarriedOI(rec, now) {
		return 0, false, false, false, time.Time{}
	}
	return rec.OpenInterest, true, false, true, rec.ObservedAt
}

func normSym(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}
