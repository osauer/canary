// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondsource

import (
	"context"
	"errors"
	"sync"
	"time"
)

// GermanBills keeps the issuer factsheets the sweep reads for the
// owner's German bills, in memory, on the life the TreasuryDirect list has:
// a factsheet is read again after treasuryBillUniverseRefresh, a failed read
// is retried after treasuryBillUniverseRetry, and a receipt serves until
// ReceiptMaxAge, the age the binding accepts
// (cashSweepGermanCandidate). A bill's issue and maturity dates do not
// change, and FetchedAt stays the time of the receipt served.
//
// Without it every rebuild fetched every listed ISIN: five requests each 30
// seconds, about 2.7 s of the rebuild, and with the issuer's site unreachable
// two 5 s timeouts ran into cashSweepResolveBudget on every rebuild. A
// request the site did not answer therefore holds every ISIN's read until the
// retry; a factsheet that answered and was refused holds only its own, so one
// bad bill cannot starve the others. A read cut short by its caller is no
// evidence about either and is not remembered.
type GermanBills struct {
	// Offline, set before the first use, asks the issuer nothing: each read
	// answers ErrOffline.
	Offline bool

	mu     sync.Mutex
	bills  map[string]GermanBill
	failed map[string]germanBillFailure
	site   germanBillFailure
	// fetch and now are test seams; nil reads the factsheet and the clock.
	fetch func(context.Context, string) (GermanBill, error)
	now   func() time.Time
}

type germanBillFailure struct {
	at  time.Time
	err error
}

func (f germanBillFailure) holds(now time.Time) bool {
	return f.err != nil && now.Sub(f.at) < treasuryBillUniverseRetry
}

func (c *GermanBills) Read(ctx context.Context, isin string) (GermanBill, error) {
	c.mu.Lock()
	fetch, clock := c.fetch, c.now
	if fetch == nil {
		fetch = fetchGermanBill
		if c.Offline {
			fetch = offlineGermanBill
		}
	}
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	kept, have := c.bills[isin]
	if have && now.Sub(kept.FetchedAt) >= ReceiptMaxAge {
		delete(c.bills, isin)
		have = false
	}
	held := c.site
	if own := c.failed[isin]; own.holds(now) {
		held = own
	}
	c.mu.Unlock()
	waiting := held.holds(now)
	if have && (waiting || now.Sub(kept.FetchedAt) < treasuryBillUniverseRefresh) {
		return kept, nil
	}
	if waiting {
		return GermanBill{}, held.err
	}
	bill, err := fetch(ctx, isin)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		switch failure := (germanBillFailure{at: clock(), err: err}); {
		case ctx.Err() != nil:
		case errors.Is(err, errGermanBillUnreachable):
			c.site = failure
		default:
			if c.failed == nil {
				c.failed = map[string]germanBillFailure{}
			}
			c.failed[isin] = failure
		}
		if have {
			return kept, nil
		}
		return GermanBill{}, err
	}
	if c.bills == nil {
		c.bills = map[string]GermanBill{}
	}
	c.bills[isin] = bill
	delete(c.failed, isin)
	c.site = germanBillFailure{}
	return bill, nil
}
