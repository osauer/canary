package daemon

import (
	"context"
	"sync"
	"time"
)

// germanBillCache keeps the issuer factsheets the sweep reads for the
// owner's German bills, in memory, on the life the TreasuryDirect list has:
// a factsheet is read again after treasuryBillUniverseRefresh, a failed read
// is retried after treasuryBillUniverseRetry, and a receipt serves until
// treasuryBillUniverseMaxAge, the age the binding accepts
// (cashSweepGermanCandidate). A bill's issue and maturity dates do not
// change, and FetchedAt stays the time of the receipt served.
//
// Without it every rebuild fetched every listed ISIN: five requests each 30
// seconds, about 2.7 s of the rebuild, and with the issuer's site unreachable
// two 5 s timeouts ran into cashSweepResolveBudget on every rebuild (measured
// 2026-12-14). One failure therefore holds every ISIN's read until the retry.
type germanBillCache struct {
	mu       sync.Mutex
	bills    map[string]germanBill
	failedAt time.Time
	failure  error
	// fetch and now are test seams; nil reads the factsheet and the clock.
	fetch func(context.Context, string) (germanBill, error)
	now   func() time.Time
}

func (c *germanBillCache) read(ctx context.Context, isin string) (germanBill, error) {
	c.mu.Lock()
	fetch, clock := c.fetch, c.now
	if fetch == nil {
		fetch = fetchGermanBill
	}
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	kept, have := c.bills[isin]
	if have && now.Sub(kept.FetchedAt) >= treasuryBillUniverseMaxAge {
		delete(c.bills, isin)
		have = false
	}
	failure, waiting := c.failure, !c.failedAt.IsZero() && now.Sub(c.failedAt) < treasuryBillUniverseRetry
	c.mu.Unlock()
	if have && (waiting || now.Sub(kept.FetchedAt) < treasuryBillUniverseRefresh) {
		return kept, nil
	}
	if waiting {
		return germanBill{}, failure
	}
	bill, err := fetch(ctx, isin)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failedAt, c.failure = clock(), err
		if have {
			return kept, nil
		}
		return germanBill{}, err
	}
	if c.bills == nil {
		c.bills = map[string]germanBill{}
	}
	c.bills[isin] = bill
	return bill, nil
}
