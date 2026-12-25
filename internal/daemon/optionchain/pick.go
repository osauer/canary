// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// QuoteFunc reads one candidate's quote within ctx, which a round ends early
// (pickNear).
type QuoteFunc func(context.Context, ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate

// usable reports whether a candidate could stand as its row: a live
// in-range call, or a priced planning call. An answer outside the delta band
// does not end its round's wait for the others.
func usable(side Side, row rpc.AddCallCandidate) bool {
	return Suggestible(side, row, side.Now()) || planned(row) && row.Planning.Price != nil
}

// roundGrace is how long a round's other quotes may run on once one of
// them has answered as a usable call (usable). Without it a strike the broker never quotes held
// its whole round, and so its horizon and the whole discovery, for the full
// quote budget, as one of four strikes once did before the open. A quote
// that answers inside the grace still competes; one that does not is a
// missing quote. Until the first answer the full budget stands, since a
// frozen quote after a daemon restart has taken longer than 1.5 s.
const roundGrace = time.Second

// pickNear quotes the three actual contracts nearest ref at once and
// keeps the best of them (pickBest). Once one has answered as a usable
// call, the others get roundGrace. It also returns an implied volatility it
// observed, to aim a further round.
func pickNear(ctx context.Context, side Side, calls []ibkrlib.ResolvedOrderContract, ref float64, quote QuoteFunc) (rpc.AddCallCandidate, float64) {
	calls = slices.Clone(calls)
	slices.SortFunc(calls, func(a, b ibkrlib.ResolvedOrderContract) int {
		return CompareDistance(a.Contract.Strike, b.Contract.Strike, ref)
	})
	candidates := make([]rpc.AddCallCandidate, min(3, len(calls)))
	round, end := context.WithCancel(ctx)
	defer end()
	var answered sync.Once
	var graceEnded atomic.Bool
	cut := make([]bool, len(candidates))
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Go(func() {
			candidates[i] = quote(round, calls[i])
			if usable(side, candidates[i]) {
				answered.Do(func() { time.AfterFunc(roundGrace, func() { graceEnded.Store(true); end() }) })
			} else if graceEnded.Load() && ctx.Err() == nil {
				cut[i] = true
			}
		})
	}
	wg.Wait()
	iv := 0.0
	for _, c := range candidates {
		if q := c.Quote; iv == 0 && q != nil && q.IV != nil && positiveFinite(*q.IV) {
			iv = *q.IV
		}
	}
	row := pickBest(side, candidates...)
	if row.Contract != nil {
		// Say on the row which strikes it was chosen without: a late quote
		// is never silently passed over.
		for i, c := range calls[:len(candidates)] {
			if cut[i] {
				row.UnansweredStrikes = append(row.UnansweredStrikes, c.Contract.Strike)
			}
		}
	}
	return row, iv
}

// pickBest keeps, in order: a live in-range option nearest its band's
// target, a closed-market option whose last delta was in range, then a
// closed-market option without a delta. Earlier candidates win ties.
func pickBest(side Side, candidates ...rpc.AddCallCandidate) rpc.AddCallCandidate {
	var best, unqualified *rpc.AddCallCandidate
	closer := func(a, b *rpc.AddCallCandidate) bool {
		target := side.BandFor(a.Contract).Target
		return b == nil || math.Abs(side.size(*a.Quote.Delta)-target) < math.Abs(side.size(*b.Quote.Delta)-target)
	}
	for i := range candidates {
		c := &candidates[i]
		switch {
		case Suggestible(side, *c, side.Now()):
			if best == nil || best.Planning != nil || closer(c, best) {
				best = c
			}
		case planned(*c) && c.Planning.DeltaStatus == "in_range":
			if best == nil || best.Planning != nil && closer(c, best) {
				best = c
			}
		case planned(*c) && unqualified == nil:
			unqualified = c
		}
	}
	if best == nil {
		best = unqualified
	}
	if best == nil {
		return rpc.AddCallCandidate{Unavailable: "No eligible " + side.Word()}
	}
	return *best
}

// Pick searches one expiry in at most two rounds. The first
// starts at spot, or for a capped range at the strike the stock's implied
// volatility puts at the target delta. Without a live in-range call, a
// second round aims with the volatility the options themselves showed, or
// repeats the first when no quote returned one (a missed quote window). The
// better call of the two rounds is kept, so a miss in one cannot empty the
// row. It also says what each round took, in milliseconds.
func Pick(ctx context.Context, side Side, spot, stockIV float64, dte int, quote QuoteFunc, near func(float64) ([]ibkrlib.ResolvedOrderContract, error)) (rpc.AddCallCandidate, string, error) {
	band := side.BandForDTE(dte)
	// The aim formula solves for a call's delta; a put of delta -d sits
	// where the call's delta is 1-d.
	aim := band.Target
	if side.Right == "P" {
		aim = 1 - band.Target
	}
	notes := []string{}
	round := func(ref float64) (rpc.AddCallCandidate, float64, error) {
		started := side.Now()
		calls, err := near(ref)
		looked := side.Now().Sub(started)
		if err != nil {
			return rpc.AddCallCandidate{}, 0, err
		}
		started = side.Now()
		row, iv := pickNear(ctx, side, calls, ref, quote)
		notes = append(notes, fmt.Sprintf("resolve=%d,quote=%d", looked.Milliseconds(), side.Now().Sub(started).Milliseconds()))
		return row, iv, nil
	}
	ref := spot
	if band.Target < .5 && stockIV > 0 {
		ref = aimStrike(spot, stockIV, dte, aim)
	}
	first, iv, err := round(ref)
	// A closed market has no live call; its planning row stands as found.
	if err != nil || Suggestible(side, first, side.Now()) || planned(first) {
		return first, strings.Join(notes, "+"), err
	}
	if iv > 0 {
		ref = aimStrike(spot, iv, dte, aim)
	}
	second, _, err := round(ref)
	if err != nil {
		return first, strings.Join(notes, "+"), nil
	}
	return pickBest(side, first, second), strings.Join(notes, "+"), nil
}

// aimStrike estimates the strike whose call delta is the target, from
// Black-Scholes with zero rates: delta = N(d1).
func aimStrike(spot, iv float64, dte int, delta float64) float64 {
	t := float64(max(dte, 1)) / 365
	d1 := math.Sqrt2 * math.Erfinv(2*delta-1)
	return spot * math.Exp(-d1*iv*math.Sqrt(t)+iv*iv*t/2)
}

// CompareDistance orders two strikes by their distance from spot, the lower
// first on a tie.
func CompareDistance(a, b, spot float64) int {
	da, db := math.Abs(a-spot), math.Abs(b-spot)
	if da < db || da == db && a < b {
		return -1
	}
	if da > db || a > b {
		return 1
	}
	return 0
}

// Suggestible is a call Add may suggest: live evidence and a delta
// inside its expiry's range. Discovery ranks with it.
func Suggestible(side Side, row rpc.AddCallCandidate, now time.Time) bool {
	return LiveEvidence(side, row, now) && side.holds(row.Contract, *row.Quote.Delta)
}

// LiveEvidence is a call whose quote and model are live, fresh and
// exact, with its price grid and a delta of the right's sign (a put's at or
// below zero, a call's at or above): what any pick needs, the owner's own
// outside the delta range included. It is never loosened for a pick.
func LiveEvidence(side Side, row rpc.AddCallCandidate, now time.Time) bool {
	q := row.Quote
	return row.Planning == nil && row.Contract != nil && len(row.PriceIncrements) > 0 && q != nil && q.Status == rpc.SetupQuoteQuoted && q.DataType == rpc.MarketDataLive && q.ModelDataType == rpc.MarketDataLive && q.Delta != nil && (side.Right == "P" && *q.Delta <= 0 || side.Right != "P" && *q.Delta >= 0) && q.IV != nil && *q.IV > 0 && !q.AsOf.IsZero() && !q.ModelAsOf.IsZero() && !q.AsOf.After(now.Add(time.Second)) && !q.ModelAsOf.After(now.Add(time.Second)) && now.Sub(q.AsOf) <= 15*time.Second && now.Sub(q.ModelAsOf) <= 15*time.Second
}

// A missing delta retains a provisional near-ATM planning row. A known delta
// outside the owner's range is never a suggested contract, even while closed.
func planned(row rpc.AddCallCandidate) bool {
	return row.Contract != nil && row.Planning != nil && (row.Planning.DeltaStatus == "in_range" || row.Planning.DeltaStatus == "unavailable")
}

// PlanningOf is what a closed session's quote says of a contract: its midpoint
// and whether its delta is known and in range.
func PlanningOf(side Side, q *rpc.SetupOptionQuote, call *rpc.ContractParams) *rpc.AddCallPlanning {
	p := &rpc.AddCallPlanning{DeltaStatus: "unavailable"}
	if q == nil {
		return p
	}
	if q.Delta != nil {
		p.DeltaStatus = "out_of_range"
		if side.holds(call, *q.Delta) {
			p.DeltaStatus = "in_range"
		}
	}
	if q.Status == rpc.SetupQuoteQuoted && q.Bid != nil && q.Ask != nil && positiveFinite(*q.Bid) && positiveFinite(*q.Ask) && *q.Bid <= *q.Ask {
		p.Price, p.PriceSource, p.ObservedAt = new((*q.Bid+*q.Ask)/2), "broker_midpoint", q.AsOf
	}
	return p
}

// Listed strikes resolved per expiry. SecDef pools strikes across expiries,
// so some nearest listed strikes do not exist for this one; eight leaves
// room for those and still yields the three quote candidates.
const resolveWidth = 8

// Batches before the complete expiry inventory becomes the fallback.
const resolveBatches = 4

// NearestListed resolves listed strikes nearest spot in parallel
// batches of resolveWidth and returns those that exist, nearest first. A
// phantom strike fails its own lookup and never takes a quote slot. SecDef
// mixes every expiry's strike spacing (1, 2.5 and 5 USD for one stock), so a batch
// can hold fewer than three real strikes; the next batch then continues
// outward, up to resolveBatches.
func NearestListed(listed []float64, spot float64, want int, resolve func(float64) (ibkrlib.ResolvedOrderContract, error)) []ibkrlib.ResolvedOrderContract {
	strikes := slices.Clone(listed)
	slices.SortFunc(strikes, func(a, b float64) int { return CompareDistance(a, b, spot) })
	out := []ibkrlib.ResolvedOrderContract{}
	for start := 0; start < len(strikes) && start < resolveWidth*resolveBatches && len(out) < want; start += resolveWidth {
		batch := strikes[start:min(start+resolveWidth, len(strikes))]
		found := make([]*ibkrlib.ResolvedOrderContract, len(batch))
		var wg sync.WaitGroup
		for i, k := range batch {
			wg.Go(func() {
				if exact, err := resolve(k); err == nil {
					found[i] = &exact
				}
			})
		}
		wg.Wait()
		for _, r := range found {
			if r != nil {
				out = append(out, *r)
			}
		}
	}
	return out
}
