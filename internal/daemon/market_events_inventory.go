// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func marketEventInventoryReceiptCurrent(md *ibkr.MarketData, now time.Time) bool {
	return md != nil && md.ShortableObserved && md.ShortableShares >= 0 && !md.ShortableTickAt.IsZero() && !md.ShortableTickAt.After(now) && now.Sub(md.ShortableTickAt) < marketEventsInventoryMaxAge
}

// readBorrowInventory owns receipt reuse and absence backoff. The transport
// callbacks borrow a subscription only for the bounded probe; releasing it
// does not erase a still-valid receipt. Nothing is restored as current on boot.
// Names in unquoted expect no market data: they are neither probed nor counted
// as missing, and the notes report them as not expected.
func (c *marketEventCache) readBorrowInventory(ctx context.Context, symbols, unquoted []string, binding ibkr.ConnectorSessionBinding, res *rpc.MarketEventsResult, current func() bool, peek func(string) *ibkr.MarketData, probe func(context.Context, string) (*ibkr.MarketData, error)) rpc.SourceHealth {
	notExpected := 0
	symbols = slices.DeleteFunc(slices.Clone(symbols), func(symbol string) bool {
		if slices.Contains(unquoted, symbol) {
			notExpected++
			return true
		}
		return false
	})
	unknown := func(note string) rpc.SourceHealth {
		return marketEventSourceHealth("borrow_inventory", rpc.SourceStatusUnknown, time.Time{}, c.now().UTC(), marketEventsInventoryMaxAge, "low", []string{note})
	}
	c.mu.Lock()
	if c.borrowInventoryGate == nil {
		c.borrowInventoryGate = make(chan struct{}, 1)
	}
	gate := c.borrowInventoryGate
	c.mu.Unlock()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return unknown("shortable-share observation canceled")
	}
	defer func() { <-gate }()
	if ctx.Err() != nil || !current() {
		return unknown("shortable-share session is no longer current")
	}
	now := c.now().UTC()
	c.retireBorrowReceipts(binding, now)
	probes, jobs, skipped := c.recallBorrowReceipts(symbols, now, peek)
	ibkrpoll.RunBounded(jobs, marketEventsBorrowPollWorkers, func(i int) {
		if ctx.Err() != nil || !current() {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, marketEventsBorrowPollBudget)
		defer cancel()
		md, err := probe(probeCtx, symbols[i])
		if ctx.Err() != nil || !current() {
			return
		}
		at := c.now().UTC()
		if marketEventInventoryReceiptCurrent(md, at) {
			probes[i] = md
			return
		}
		// Cancellation, a subscription setup failure or a reconnect did not
		// complete a missing-tick observation and cannot suppress later work.
		if errors.Is(err, context.DeadlineExceeded) || ibkrpoll.IsSubscriptionRejected(err) {
			c.rememberShortableAbsent(symbols[i], at, binding)
		}
	})
	if ctx.Err() != nil || !current() {
		return unknown("shortable-share session changed or observation canceled")
	}
	now = c.now().UTC()
	reading := collectBorrowInventory(symbols, probes, now)
	observations := reading.records
	// Persist only when new ticks actually arrived or records changed, and key
	// the persisted envelope by newest tick receipt time rather than wall-clock
	// now so unchanged polls hit saveMarketDocument's SHA-256 skip instead of
	// committing every 5s/30s.
	changed := len(jobs) > 0 || (len(observations) > 0 && c.borrowReceiptsDiffer(observations))
	if changed && len(observations) > 0 {
		persistAt := reading.newest
		if persistAt.IsZero() {
			persistAt = now
		}
		if err := c.persistBorrowInventory(ctx, persistAt, observations); err != nil {
			return unknown("shortable-share observations could not be retained")
		}
	}
	if ctx.Err() != nil || !current() {
		return unknown("shortable-share session changed before publication")
	}
	c.keepBorrowReceipts(observations, binding)
	res.Flags = append(res.Flags, reading.flags...)
	status, confidence := borrowInventoryStatus(len(observations), len(symbols))
	notes := []string{fmt.Sprintf("current shortable-share receipts cover %d/%d expected symbols", len(observations), len(symbols))}
	if notExpected > 0 {
		notes = append(notes, fmt.Sprintf("%d held symbols expect no market data and are not expected to report shortable shares", notExpected))
	}
	if skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d missing-tick probes are in bounded backoff", skipped))
	}
	health := marketEventSourceHealth("borrow_inventory", status, reading.oldest, now, marketEventsInventoryMaxAge, confidence, notes)
	c.scheduleBorrowRetry(&health, symbols, observations, now)
	return health
}

// retireBorrowReceipts drops every receipt and absence of an earlier session,
// and those past their age.
func (c *marketEventCache) retireBorrowReceipts(binding ibkr.ConnectorSessionBinding, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shortableBinding != binding {
		c.shortableBinding = binding
		c.shortableAbsent, c.shortableReceipts = nil, nil
	}
	for symbol, at := range c.shortableAbsent {
		if at.After(now) || now.Sub(at) >= marketEventsShortableAbsentRetry {
			delete(c.shortableAbsent, symbol)
		}
	}
	for symbol, rec := range c.shortableReceipts {
		if rec.AsOf.After(now) || now.Sub(rec.AsOf) >= marketEventsInventoryMaxAge {
			delete(c.shortableReceipts, symbol)
		}
	}
}

// recallBorrowReceipts returns the current receipt of each symbol that has
// one, the indexes still to probe up to the cache limit, and how many symbols
// are in absence backoff.
func (c *marketEventCache) recallBorrowReceipts(symbols []string, now time.Time, peek func(string) *ibkr.MarketData) (probes []*ibkr.MarketData, jobs []int, skipped int) {
	probes = make([]*ibkr.MarketData, len(symbols))
	jobs = make([]int, 0, min(len(symbols), marketEventsInventoryCacheLimit))
	for i, sym := range symbols {
		// A newly arrived tick outranks a previous negative probe, including
		// one received by another active subscription during its backoff.
		if md := peek(sym); marketEventInventoryReceiptCurrent(md, now) {
			probes[i] = md
			continue
		}
		c.mu.Lock()
		rec, ok := c.shortableReceipts[sym]
		c.mu.Unlock()
		if ok {
			probes[i] = inventoryRecordData(rec)
			continue
		}
		if c.shortableAbsentRecently(sym, now) {
			skipped++
			continue
		}
		if len(jobs) < marketEventsInventoryCacheLimit {
			jobs = append(jobs, i)
		}
	}
	return probes, jobs, skipped
}

// borrowInventoryReading is the current receipts of one read by symbol, the
// flags they raise and the oldest and newest tick among them.
type borrowInventoryReading struct {
	records        map[string]marketEventBorrowInventoryRecord
	flags          []rpc.MarketEventFlag
	oldest, newest time.Time
}

// collectBorrowInventory keeps the receipts that are still current.
func collectBorrowInventory(symbols []string, probes []*ibkr.MarketData, now time.Time) borrowInventoryReading {
	r := borrowInventoryReading{records: make(map[string]marketEventBorrowInventoryRecord)}
	for i, md := range probes {
		if !marketEventInventoryReceiptCurrent(md, now) {
			continue
		}
		sym := symbols[i]
		r.records[sym] = marketEventBorrowInventoryRecord{Symbol: sym, ShortableShares: md.ShortableShares, AsOf: md.ShortableTickAt, DataType: md.DataType, Delayed: md.IsDelayed}
		if r.oldest.IsZero() || md.ShortableTickAt.Before(r.oldest) {
			r.oldest = md.ShortableTickAt
		}
		if r.newest.IsZero() || md.ShortableTickAt.After(r.newest) {
			r.newest = md.ShortableTickAt
		}
		if flag, ok := marketEventBorrowInventoryFlag(sym, *md, now); ok {
			r.flags = append(r.flags, flag)
		}
	}
	return r
}

// borrowReceiptsDiffer reports a record the retained receipts lack or hold
// with other values.
func (c *marketEventCache) borrowReceiptsDiffer(observations map[string]marketEventBorrowInventoryRecord) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for sym, rec := range observations {
		if prev, ok := c.shortableReceipts[sym]; !ok || prev != rec {
			return true
		}
	}
	return false
}

// keepBorrowReceipts retains the records for this session, within the cache
// limit, and clears the absence of every symbol that reported.
func (c *marketEventCache) keepBorrowReceipts(observations map[string]marketEventBorrowInventoryRecord, binding ibkr.ConnectorSessionBinding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shortableBinding != binding {
		return
	}
	if c.shortableReceipts == nil {
		c.shortableReceipts = make(map[string]marketEventBorrowInventoryRecord)
	}
	for sym, rec := range observations {
		delete(c.shortableAbsent, sym)
		if _, exists := c.shortableReceipts[sym]; exists || len(c.shortableReceipts) < marketEventsInventoryCacheLimit {
			c.shortableReceipts[sym] = rec
		}
	}
}

// borrowInventoryStatus grades how many of the expected symbols reported.
func borrowInventoryStatus(observed, expected int) (status, confidence string) {
	switch {
	case expected > 0 && observed == expected:
		return rpc.SourceStatusOK, "medium"
	case observed > 0:
		return rpc.SourceStatusPartial, "medium-low"
	}
	return rpc.SourceStatusUnknown, "low"
}

// scheduleBorrowRetry sets the health row's next attempt to the first absence
// backoff that ends.
func (c *marketEventCache) scheduleBorrowRetry(health *rpc.SourceHealth, symbols []string, observations map[string]marketEventBorrowInventoryRecord, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sym := range symbols {
		if _, observed := observations[sym]; observed {
			continue
		}
		if at, absent := c.shortableAbsent[sym]; absent && !at.After(now) {
			next := at.Add(marketEventsShortableAbsentRetry)
			if now.Before(next) && (health.NextAttempt == nil || next.Before(*health.NextAttempt)) {
				health.NextAttempt = &next
			}
		}
	}
}

func inventoryRecordData(rec marketEventBorrowInventoryRecord) *ibkr.MarketData {
	return &ibkr.MarketData{ShortableObserved: true, ShortableShares: rec.ShortableShares, ShortableTickAt: rec.AsOf, DataType: rec.DataType, IsDelayed: rec.Delayed}
}
