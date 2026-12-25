// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// contractCache is the connector's record of the option contracts it has
// resolved, and the bulk lookup that fills it for an expiry.
type contractCache interface {
	IsOptionChainPrewarmed(symbol, tradingClass, expiry string) bool
	IsOptionContractCached(symbol, tradingClass, expiry string, strike float64, right string) bool
	PrewarmOptionChain(ctx context.Context, symbol string, expiries []string, tradingClass string, timeout time.Duration) []ibkrlib.PrewarmOptionChainResult
}

// prewarm resolves the expiry's contracts in one bulk lookup
// when any requested leg is not cached yet, so legs do not each send their
// own contract lookup. It reports whether that lookup ran and completed:
// only then does the cache say which strikes the expiry lists. A leg whose
// contract is still not cached (the lookup failed or timed out) resolves its
// own contract when it opens its line.
func prewarm(ctx context.Context, c contractCache, symbol, tradingClass, expiryYMD string, rows []rpc.ChainStrike, wantCalls, wantPuts bool) bool {
	if c.IsOptionChainPrewarmed(symbol, tradingClass, expiryYMD) {
		return true
	}
	for _, row := range rows {
		for _, right := range rightsOf(wantCalls, wantPuts) {
			if c.IsOptionContractCached(symbol, tradingClass, expiryYMD, row.Strike, right) {
				continue
			}
			// One bound for every route the lookup tries.
			lookupCtx, cancel := context.WithTimeout(ctx, prewarmTimeout)
			defer cancel()
			results := c.PrewarmOptionChain(lookupCtx, symbol, []string{expiryYMD}, tradingClass, prewarmTimeout)
			return len(results) == 1 && results[0].Err == nil && results[0].Dropped == 0 && results[0].Listed > 0
		}
	}
	return false
}

// listedStrikes keeps the strikes whose contract for a requested right
// the connection has resolved.
func listedStrikes(c *ibkrlib.Connector, symbol, tradingClass, expiryYMD string, strikes []float64, wantCalls, wantPuts bool) []float64 {
	var out []float64
	for _, strike := range strikes {
		for _, right := range rightsOf(wantCalls, wantPuts) {
			if c.IsOptionContractCached(symbol, tradingClass, expiryYMD, strike, right) {
				out = append(out, strike)
				break
			}
		}
	}
	return out
}

func rightsOf(wantCalls, wantPuts bool) []string {
	var rights []string
	if wantCalls {
		rights = append(rights, "C")
	}
	if wantPuts {
		rights = append(rights, "P")
	}
	return rights
}

// legReader is the connector surface one live chain leg reads; the
// IBKR connector is the one in production.
type legReader interface {
	HoldOption(ctx context.Context, underlying, tradingClass, expiryYMD string, strike float64, right string) (string, func() error, error)
	MarketDataForSymbol(key string) (*ibkrlib.MarketData, bool)
	SubscriptionRejectCh(key string) <-chan ibkrlib.SubscriptionRejection
	OptionIV(key string) (float64, bool)
	OptionGreeksObserved(key string) (ibkrlib.Greeks, ibkrlib.GreekComponents, bool)
	OptionPrevClose(key string) (float64, bool)
	CachedOptionContractID(symbol, tradingClass, expiry string, strike float64, right string) (int, bool)
}

// readLegs fills every requested leg of rows in place, each on a line
// from gate, and returns how many legs it asked for and how many got no line.
// The call and put of one strike write disjoint fields of the same row.
func readLegs(ctx context.Context, r legReader, gate *lineGate, load lineLoad, rows []rpc.ChainStrike, symbol, tradingClass, expiryYMD string, wantCalls, wantPuts bool, window time.Duration, deadline time.Time) (legs, busy int) {
	type job struct {
		idx   int
		right string
	}
	var jobs []job
	for idx := range rows {
		for _, right := range rightsOf(wantCalls, wantPuts) {
			jobs = append(jobs, job{idx: idx, right: right})
		}
	}
	var busyMu sync.Mutex
	runOnLines(ctx, gate, load, deadline, jobs, func(j job, ticket *lineTicket) {
		readLeg(ctx, r, ticket, &rows[j.idx], symbol, tradingClass, expiryYMD, j.right, window)
	}, func(j job) {
		markLegUnavailable(&rows[j.idx], j.right, statusLineBusy)
		busyMu.Lock()
		busy++
		busyMu.Unlock()
	})
	return len(jobs), busy
}

// legFields points at one side's fields of a chain row.
type legFields struct {
	bid, ask, last, prevClose, iv, delta, gamma, theta, vega **float64
	oi, volume                                               **int64
	conID                                                    *int
	asOf                                                     *time.Time
	dataStatus, ivStatus, oiStatus                           *string
}

func legOf(row *rpc.ChainStrike, right string) legFields {
	if right == "C" {
		return legFields{&row.CallBid, &row.CallAsk, &row.CallLast, &row.CallPrevClose, &row.CallIV, &row.CallDelta, &row.CallGamma, &row.CallTheta, &row.CallVega,
			&row.CallOI, &row.CallVolume, &row.CallConID, &row.CallAsOf, &row.CallDataStatus, &row.CallIVStatus, &row.CallOIStatus}
	}
	return legFields{&row.PutBid, &row.PutAsk, &row.PutLast, &row.PutPrevClose, &row.PutIV, &row.PutDelta, &row.PutGamma, &row.PutTheta, &row.PutVega,
		&row.PutOI, &row.PutVolume, &row.PutConID, &row.PutAsOf, &row.PutDataStatus, &row.PutIVStatus, &row.PutOIStatus}
}

// legObservation is what one leg's line delivered. Zero prices and nil
// pointers are unobserved.
type legObservation struct {
	bid, ask, last, prevClose, iv float64
	greeks                        ibkrlib.Greeks
	seen                          ibkrlib.GreekComponents
	oi, volume                    *int64
}

func (o *legObservation) read(r legReader, key string) {
	if d, ok := r.MarketDataForSymbol(key); ok && d != nil {
		if d.Bid > 0 {
			o.bid = d.Bid
		}
		if d.Ask > 0 {
			o.ask = d.Ask
		}
		if d.Last > 0 {
			o.last = d.Last
		}
		if d.OpenIntObserved {
			o.oi = new(d.OpenInt)
		}
		if d.VolumeObserved {
			o.volume = new(d.Volume)
		}
	}
	if v, ok := r.OptionIV(key); ok && v > 0 {
		o.iv = v
	}
	if g, seen, ok := r.OptionGreeksObserved(key); ok {
		o.greeks, o.seen = g, seen
	}
}

// complete is a leg with nothing left to wait for: both sides of the quote,
// the model tick and open interest.
func (o *legObservation) complete() bool {
	return o.bid > 0 && o.ask > 0 && o.iv > 0 && o.oi != nil
}

// readLeg holds one line for the leg and collects its quote, model IV,
// Greeks and open interest under one window, finishing as soon as all have
// arrived. Until 2026-12 it waited for them one after another, and a model
// tick landing more than a second after the first quote was lost while the
// line was still open.
func readLeg(ctx context.Context, r legReader, ticket *lineTicket, row *rpc.ChainStrike, symbol, tradingClass, expiryYMD, right string, window time.Duration) {
	key, releaseOption, err := r.HoldOption(ctx, symbol, tradingClass, expiryYMD, row.Strike, right)
	ticket.opened()
	if err != nil {
		markLegUnavailable(row, right, "subscribe_error")
		return
	}
	defer func() { _ = releaseOption() }()

	var obs legObservation
	err = ibkrpoll.UntilWithReject(ctx, time.Now().Add(window), r.SubscriptionRejectCh(key), key, func() bool {
		obs.read(r, key)
		return obs.complete()
	})
	if ibkrpoll.IsSubscriptionRejected(err) {
		markLegUnavailable(row, right, "subscribe_error")
		return
	}
	obs.read(r, key)
	if px, ok := r.OptionPrevClose(key); ok && px > 0 {
		obs.prevClose = px
	}
	leg := legOf(row, right)
	*leg.bid, *leg.ask, *leg.last, *leg.prevClose, *leg.iv = broker.Positive(obs.bid), broker.Positive(obs.ask), broker.Positive(obs.last), broker.Positive(obs.prevClose), broker.Positive(obs.iv)
	*leg.delta, *leg.gamma, *leg.theta, *leg.vega = nil, nil, nil, nil
	if obs.seen.Delta {
		*leg.delta = new(obs.greeks.Delta)
	}
	if obs.seen.Gamma {
		*leg.gamma = new(obs.greeks.Gamma)
	}
	if obs.seen.Theta {
		*leg.theta = new(obs.greeks.Theta)
	}
	if obs.seen.Vega {
		*leg.vega = new(obs.greeks.Vega)
	}
	*leg.oi, *leg.volume = obs.oi, obs.volume
	if id, ok := r.CachedOptionContractID(symbol, tradingClass, expiryYMD, row.Strike, right); ok {
		*leg.conID = id
	}
	*leg.asOf = time.Now()
	*leg.dataStatus = legDataStatus(obs.bid, obs.ask, obs.last, obs.prevClose, obs.iv, *leg.delta)
	*leg.ivStatus = "unavailable"
	if obs.iv > 0 {
		*leg.ivStatus = "ok"
	}
	*leg.oiStatus = "unavailable"
	if obs.oi != nil {
		*leg.oiStatus = "ok"
	}
}

func legDataStatus(bid, ask, last, prevClose, iv float64, delta *float64) string {
	switch {
	case bid > 0 || ask > 0 || last > 0:
		return "quoted"
	case prevClose > 0:
		return "prev_close"
	case iv > 0 || delta != nil:
		return "model_only"
	default:
		return "no_quote"
	}
}

func markLegUnavailable(row *rpc.ChainStrike, right, status string) {
	if status == "" {
		status = "unavailable"
	}
	leg := legOf(row, right)
	*leg.asOf = time.Now()
	*leg.dataStatus = status
	*leg.ivStatus = "unavailable"
	*leg.oiStatus = "unavailable"
}
