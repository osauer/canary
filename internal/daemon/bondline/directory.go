// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	// A bond line's identity does not change during a day.
	bondDetailsTTL = 24 * time.Hour
	// A lookup the gateway answered with "no such line" is retried after
	// this, so an identifier IBKR does not list is not asked every cycle; any
	// other failure (no gateway, a timeout, a session change) is retried
	// after detailsTransientRetry.
	bondDetailsRetry      = 10 * time.Minute
	detailsTransientRetry = 30 * time.Second
	DetailsWait           = 5 * time.Second
	// A quote is reused for a minute: the proposal cadence is 30 seconds and
	// a bill's price does not need a line per cycle.
	QuoteTTL          = time.Minute
	bondQuoteErrorTTL = 30 * time.Second
	QuoteTimeout      = 3 * time.Second
)

// Directory caches bond lines by request and recent quotes by contract
// id. Lookups for one request share one gateway call; fetch returns the
// lookup's trace (nil when nothing was asked), kept with its answer.
type Directory struct {
	mu       sync.Mutex
	lines    map[string]bondLinesEntry
	quotes   map[int]bondQuoteEntry
	inflight map[string]chan struct{}
	// quoteInflight marks the lines a detached quote read is running for, one
	// at a time per line.
	quoteInflight map[int]bool
	fetch         func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error)
	quote         func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error)
	now           func() time.Time
}

// NewDirectory returns an empty directory that asks fetch for lines and
// quote for quotes; a nil now reads the wall clock.
func NewDirectory(
	fetch func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error),
	quote func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error),
	now func() time.Time,
) *Directory {
	return &Directory{fetch: fetch, quote: quote, now: now}
}

type bondLinesEntry struct {
	lines []ibkrlib.BondContractDetails
	trace *ibkrlib.BondLookupTrace
	err   error
	at    time.Time
}

type bondQuoteEntry struct {
	quote rpc.BondQuote
	err   error
	at    time.Time
}

// ErrLookupPending means the lookup is still running; the next read
// finds its answer.
var ErrLookupPending = errors.New("bond contract lookup still running")

func (d *Directory) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// bondRequestKey keys a lookup by what it asks: the types in order, the
// identifier or contract id, and the currency.
func bondRequestKey(r ibkrlib.BondContractRequest) string {
	secTypes, _ := r.AskedSecTypes()
	asked := strings.Join(secTypes, "+") + "|"
	if r.ConID > 0 {
		return asked + "CONID:" + strconv.Itoa(r.ConID) + "|" + wording.Code(r.Currency)
	}
	return asked + strings.ToUpper(strings.TrimSpace(r.IDType)) + ":" + strings.ToUpper(strings.TrimSpace(r.ID)) + "|" + wording.Code(r.Currency)
}

// Lookup returns the lines a request names, from the cache when it is fresh.
// A cold lookup runs detached from the caller, who waits at most wait for it.
func (d *Directory) Lookup(ctx context.Context, r ibkrlib.BondContractRequest, wait time.Duration) ([]ibkrlib.BondContractDetails, error) {
	e, err := d.lookupEntry(ctx, r, wait)
	return e.lines, err
}

// lookupEntry is Lookup with the answer's trace and time; the entry is
// zero while the lookup is still running.
func (d *Directory) lookupEntry(ctx context.Context, r ibkrlib.BondContractRequest, wait time.Duration) (bondLinesEntry, error) {
	key := bondRequestKey(r)
	d.mu.Lock()
	if d.lines == nil {
		d.lines, d.inflight = map[string]bondLinesEntry{}, map[string]chan struct{}{}
	}
	if e, ok := d.lines[key]; ok {
		if d.clock().Sub(e.at) < bondLinesTTL(e.err) {
			d.mu.Unlock()
			e.lines = slices.Clone(e.lines)
			return e, e.err
		}
	}
	done, running := d.inflight[key]
	if !running {
		done = make(chan struct{})
		d.inflight[key] = done
		fetch := d.fetch
		// Each security type asked gets its own budget.
		budget := DetailsWait * time.Duration(max(len(r.SecTypes), 1))
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
			defer cancel()
			var lines []ibkrlib.BondContractDetails
			var trace *ibkrlib.BondLookupTrace
			err := errors.New("no bond contract source is attached")
			if fetch != nil {
				lines, trace, err = fetch(fetchCtx, r)
			}
			d.mu.Lock()
			d.lines[key] = bondLinesEntry{lines: lines, trace: trace, err: err, at: d.clock()}
			delete(d.inflight, key)
			d.mu.Unlock()
			close(done)
		}()
	}
	d.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		return bondLinesEntry{}, ErrLookupPending
	case <-ctx.Done():
		return bondLinesEntry{}, ctx.Err()
	}
	d.mu.Lock()
	e := d.lines[key]
	d.mu.Unlock()
	e.lines = slices.Clone(e.lines)
	return e, e.err
}

// bondLinesTTL is how long a lookup's answer is reused.
func bondLinesTTL(err error) time.Duration {
	switch {
	case err == nil:
		return bondDetailsTTL
	case errors.Is(err, ibkrlib.ErrContractNoDefinition), errors.Is(err, ibkrlib.ErrBondContractNotFound):
		return bondDetailsRetry
	}
	return detailsTransientRetry
}

// QuoteFor reads one quote for a line, reusing a recent one.
func (d *Directory) QuoteFor(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
	d.mu.Lock()
	if d.quotes == nil {
		d.quotes = map[int]bondQuoteEntry{}
	}
	if e, ok := d.quotes[line.ConID]; ok {
		ttl := QuoteTTL
		if e.err != nil {
			ttl = bondQuoteErrorTTL
		}
		if d.clock().Sub(e.at) < ttl {
			d.mu.Unlock()
			return *rpc.CloneBondQuote(&e.quote), e.err
		}
	}
	quote := d.quote
	d.mu.Unlock()
	if quote == nil {
		return rpc.BondQuote{}, errors.New("no bond quote source is attached")
	}
	q, err := quote(ctx, line)
	d.mu.Lock()
	d.quotes[line.ConID] = bondQuoteEntry{quote: *rpc.CloneBondQuote(&q), err: err, at: d.clock()}
	d.mu.Unlock()
	return q, err
}

// FillQuote copies a market-data observation into a bond quote and
// judges freshness: only a live bid or ask is fresh.
func FillQuote(q *rpc.BondQuote, d *ibkrlib.MarketData) {
	q.Bid, q.Ask, q.Last, q.Close = broker.Positive(d.Bid), broker.Positive(d.Ask), broker.Positive(d.Last), broker.Positive(d.Close)
	q.BidYield, q.AskYield, q.LastYield = cloneFloat64Ptr(d.BidYield), cloneFloat64Ptr(d.AskYield), cloneFloat64Ptr(d.LastYield)
	q.DataType = bondFeedName(d.FeedType)
	if d.FeedPending {
		q.DataType = bondFeedName(0)
	}
	twoSided := q.Bid != nil || q.Ask != nil
	switch {
	case twoSided && d.FeedType == 1 && !d.FeedPending:
		q.Fresh = true
	case twoSided:
		q.StaleReason = "the bid or ask is " + q.DataType + ", not live"
	case q.Last != nil:
		q.StaleReason = "no bid or ask; only a last trade"
	case q.Close != nil:
		q.StaleReason = "no bid or ask; only the previous close"
	default:
		q.StaleReason = "no price arrived"
	}
}

func bondFeedName(feed int) string {
	switch feed {
	case 1:
		return "live"
	case 2:
		return "frozen"
	case 3:
		return "delayed"
	case 4:
		return "delayed_frozen"
	}
	return "unknown"
}

// CachedQuote returns the directory's most recent quote for a contract id,
// however old, without reading one; the caller judges its age by AsOf.
func (d *Directory) CachedQuote(conID int) (rpc.BondQuote, bool) {
	if d == nil {
		return rpc.BondQuote{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.quotes[conID]
	if !ok || e.err != nil && !e.quote.HasPrice() {
		return rpc.BondQuote{}, false
	}
	return *rpc.CloneBondQuote(&e.quote), true
}

// RefreshQuoteDetached reads a quote for a line in the background, one read
// per line at a time, so a positions read never waits on the gateway.
func (d *Directory) RefreshQuoteDetached(line ibkrlib.BondContractDetails) {
	if d == nil || line.ConID <= 0 {
		return
	}
	d.mu.Lock()
	if d.quoteInflight == nil {
		d.quoteInflight = map[int]bool{}
	}
	if d.quoteInflight[line.ConID] || d.quote == nil {
		d.mu.Unlock()
		return
	}
	d.quoteInflight[line.ConID] = true
	d.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), QuoteTimeout+2*time.Second)
		defer cancel()
		_, _ = d.QuoteFor(ctx, line)
		d.mu.Lock()
		delete(d.quoteInflight, line.ConID)
		d.mu.Unlock()
	}()
}
