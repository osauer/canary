// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// instrumentKinds are the regime inputs that are not listed shares or
// funds: the volatility indices and the yen pair.
var instrumentKinds = map[string]string{
	"VIX":     "IND",
	"VIX3M":   "IND",
	"VVIX":    "IND",
	"USD.JPY": "CASH",
}

// instrument names a regime input by symbol and kind, so a broker can
// refuse a kind it does not supply rather than read another security under
// the same letters. A refused input is named in the publication.
func instrument(symbol string) broker.Instrument {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	kind := instrumentKinds[sym]
	if kind == "" {
		kind = "STK"
	}
	return broker.Instrument{Symbol: sym, SecType: kind}
}

// readAll drives the regime fetchers in parallel and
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
// on their own derived contexts (NewReader uses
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
type Reading struct {
	Snapshot *rpc.RegimeSnapshotResult
	Complete bool
}

// Read reads the eight rows in parallel: the six the reader owns, and
// gamma and breadth, which their own producers serve.
func (deps *Reader) Read(
	ctx context.Context,
	gamma func(context.Context) rpc.RegimeGammaZero,
	breadth func(context.Context) rpc.RegimeBreadth,
	contentionMsg func() string,
) Reading {
	return readAll(
		ctx,
		func(c context.Context) rpc.RegimeVIXTerm { return readVIXTerm(c, deps) },
		func(c context.Context) rpc.RegimeVolOfVol { return readVolOfVol(c, deps) },
		func(c context.Context) rpc.RegimeHYGSPYDivergence { return readHYGSPY(c, deps) },
		func(c context.Context) rpc.RegimeCreditSpreads { return readCreditSpreads(c, deps) },
		func(c context.Context) rpc.RegimeFundingStress { return readFundingStress(c, deps) },
		func(c context.Context) rpc.RegimeUSDJPY { return readUSDJPY(c, deps) },
		gamma,
		breadth,
		contentionMsg,
		deps.now,
	)
}

func readAll(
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
) Reading {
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
				Notes:  GammaNotes(),
				Status: rpc.RegimeStatusError,
				Envelope: rpc.GammaZeroSPXResult{
					Status: rpc.GammaZeroStatusError,
					Error:  exceededMsg,
				},
			}
		}
		if !received["breadth"] {
			res.Breadth = BreadthRow(nil, context.DeadlineExceeded, now)
		}
	}

	res.AsOf = now()
	return Reading{Snapshot: res, Complete: !deadlineFired && len(received) == 8}
}

// Reader is the dependency surface the deps-driven indicators share:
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
type Reader struct {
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
	officialSeries func(ctx context.Context, seriesID string) ([]SeriesPoint, error)
	vvixSeries     func(ctx context.Context) ([]SeriesPoint, error)
	vix3mSeries    func(ctx context.Context) ([]SeriesPoint, error)
	logWarnf       func(format string, args ...any)
	// gaps collects the inputs the broker does not supply; nil in tests that
	// build their own deps.
	Gaps *Gaps
	// now is the fetchers' clock. Tests pin it so
	// calendar-keyed behavior (the closed-date day-change pin, the
	// off-hours banding branch) is deterministic regardless of when the
	// suite runs.
	now func() time.Time
}

// NewReader wires the deps struct to the broker connection. Each
// input is named by symbol and kind (instrument): IBKR reads it by
// symbol as it always has, and a broker that does not supply the kind answers
// without a request, which the snapshot marks unsupplied.
func NewReader(reads broker.Reads, sources Sources, logWarnf func(format string, args ...any), seriesCache *SeriesCache, historyCache *HistoryCache, now func() time.Time) *Reader {
	officialSeries := sources.Official
	vvixSeries := sources.VVIX
	vix3mSeries := sources.VIX3M
	if seriesCache != nil {
		officialSeries = func(ctx context.Context, seriesID string) ([]SeriesPoint, error) {
			return seriesCache.Fetch(ctx, seriesID, sources.Official)
		}
		if sources.VVIX != nil {
			vvixSeries = func(ctx context.Context) ([]SeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VVIX", func(ctx context.Context, _ string) ([]SeriesPoint, error) {
					return sources.VVIX(ctx)
				})
			}
		}
		if sources.VIX3M != nil {
			vix3mSeries = func(ctx context.Context) ([]SeriesPoint, error) {
				return seriesCache.Fetch(ctx, "CBOE_VIX3M", func(ctx context.Context, _ string) ([]SeriesPoint, error) {
					return sources.VIX3M(ctx)
				})
			}
		}
	}
	look := func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		return reads.BriefQuote(ctx, instrument(symbol), fields, timeout, done)
	}
	gaps := &Gaps{}
	noted := func(sym string, q quotes.BriefPrice) quotes.BriefPrice {
		gaps.Add(sym, q.Refusal)
		return q
	}
	return &Reader{
		snapshot: func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice {
			return noted(sym, quotes.BriefPriceOf(quotes.ReadTicksFrom(ctx, look, sym, timeout, logWarnf)))
		},
		snapshotWith52WHigh: func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice {
			return noted(sym, quotes.ReadWith52WeekHigh(ctx, look, sym, timeout, logWarnf))
		},
		history: func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
			fetch := dailyBars(reads)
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
			bars, fetched, err := FetchSettled(ctx, historyCache, reads, sym, days, at)
			gaps.Add(sym, quotes.BrokerRefusal(err))
			return settledBarsAt(bars, fetched, at), err
		},
		Gaps:           gaps,
		officialSeries: officialSeries,
		vvixSeries:     vvixSeries,
		vix3mSeries:    vix3mSeries,
		logWarnf:       logWarnf,
		now:            now,
	}
}

// Sources are the regime inputs that read no broker: the official
// series (FRED, the Federal Reserve, Treasury) and Cboe's VVIX and VIX3M
// closes.
type Sources struct {
	Official    func(ctx context.Context, seriesID string) ([]SeriesPoint, error)
	VVIX, VIX3M func(ctx context.Context) ([]SeriesPoint, error)
}

// PublicSources read the public sites; a test daemon swaps in its own
// through Server.regimeSourcesForTest so no test reaches the network.
func PublicSources() Sources {
	return Sources{
		Official: fetchOfficialRegimeSeries,
		VVIX:     fetchCBOEVVIXSeries,
		VIX3M:    fetchCBOEVIX3MSeries,
	}
}

// dailyBars reads a regime input's daily bars through the broker
// connection, in the shape the regime's caches hold.
func dailyBars(reads broker.Reads) func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	return func(ctx context.Context, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
		if reads == nil {
			return nil, errors.New("no broker connection")
		}
		bars, err := reads.DailyBars(ctx, instrument(sym), days)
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

func boundedSnapshot(ctx context.Context, deps *Reader, sym string, budget time.Duration) quotes.BriefPrice {
	return boundedSnapshotCall(ctx, budget, func() quotes.BriefPrice { return deps.snapshot(ctx, sym, budget) })
}

// boundedSnapshotWith52WHigh is the boundedSnapshot wrapper for the
// snapshotWith52WHigh dep variant. Same rationale and structure.
func boundedSnapshotWith52WHigh(ctx context.Context, deps *Reader, sym string, budget time.Duration) quotes.BriefPrice {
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

// warnDeps is the per-deps log shim. Production deps wire logWarnf to
// the daemon logger; tests inject a capture closure; nil is a no-op
// for the rare caller that doesn't care.
func warnDeps(d *Reader, format string, args ...any) {
	if d == nil || d.logWarnf == nil {
		return
	}
	// An input the broker refuses is named in the publication
	// (GapWarnings), not logged as a fault on every refresh.
	for _, arg := range args {
		if err, ok := arg.(error); ok && quotes.BrokerRefusal(err) != nil {
			return
		}
	}
	d.logWarnf(format, args...)
}
