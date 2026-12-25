// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// shortableAbsentRecently reports whether sym's shortable tick was
// observed absent within the last shortableAbsentRetry.
func (c *Cache) shortableAbsentRecently(sym string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.shortableAbsent[sym]
	return ok && !at.After(now) && now.Sub(at) < shortableAbsentRetry
}

// rememberShortableAbsent records that sym ran a full poll budget at now
// without the shortable tick arriving. It records nothing when binding is no
// longer the connector session the memory belongs to, or when the memory
// already holds inventoryCacheLimit symbols.
func (c *Cache) rememberShortableAbsent(sym string, now time.Time, binding ibkrlib.ConnectorSessionBinding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shortableBinding != binding {
		return
	}
	if c.shortableAbsent == nil {
		c.shortableAbsent = make(map[string]time.Time)
	}
	if len(c.shortableAbsent) >= inventoryCacheLimit {
		return
	}
	c.shortableAbsent[sym] = now
}

// ClearShortableAbsence drops all absence records. Called on gateway
// (re)connect: a fresh handshake is the event after which a previously
// silent shortable feed can plausibly start delivering.
func (c *Cache) ClearShortableAbsence() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shortableAbsent = nil
	c.shortableReceipts = nil
	c.shortableBinding = ibkrlib.ConnectorSessionBinding{}
}

func (c *Cache) borrowInventory(ctx context.Context, symbols, unquoted []string, hold HoldLine, connector *ibkrlib.Connector, now time.Time, res *rpc.MarketEventsResult) rpc.SourceHealth {
	if c.noIBKRHosts {
		return sourceHealth("borrow_inventory", rpc.SourceStatusNotApplicable, time.Time{}, now, inventoryMaxAge, "none", []string{"IBKR only"})
	}
	open := c.openInventoryTransport
	if open == nil {
		open = func() (InventoryTransport, bool) { return c.connectorInventoryTransport(hold, connector) }
	}
	transport, ok := open()
	if !ok {
		return sourceHealth("borrow_inventory", rpc.SourceStatusUnknown, time.Time{}, now, inventoryMaxAge, "low", []string{"IBKR gateway is unavailable; shortable-share inventory is unknown"})
	}
	return c.readBorrowInventory(ctx, symbols, unquoted, transport.Binding, res, transport.Current, transport.Peek, transport.Probe)
}

// InventoryTransport is the broker session a shortable-share read is
// fenced to and the tick-236 reads it borrows; see readBorrowInventory.
type InventoryTransport struct {
	Binding ibkrlib.ConnectorSessionBinding
	Current func() bool
	Peek    func(string) *ibkrlib.MarketData
	Probe   func(context.Context, string) (*ibkrlib.MarketData, error)
}

// connectorInventoryTransport binds the shortable-share read to connector's
// ready session; false means no usable session.
func (c *Cache) connectorInventoryTransport(hold HoldLine, connector *ibkrlib.Connector) (InventoryTransport, bool) {
	binding, ready := connector.CaptureSession()
	if !ready || hold == nil || connector.BackendLink().Down {
		return InventoryTransport{}, false
	}
	peek := func(sym string) *ibkrlib.MarketData { return connector.MarketDataSnapshot()[sym] }
	return InventoryTransport{
		Binding: binding,
		Current: func() bool { return connector.SessionCurrent(binding) && !connector.BackendLink().Down },
		Peek:    peek,
		Probe: func(probeCtx context.Context, sym string) (*ibkrlib.MarketData, error) {
			release, err := hold(probeCtx, sym)
			if err != nil {
				return nil, err
			}
			defer release()
			err = ibkrpoll.MarketData(probeCtx, connector, sym, time.Now().Add(borrowPollBudget), func(md *ibkrlib.MarketData) bool {
				return inventoryReceiptCurrent(md, c.now().UTC())
			})
			return peek(sym), err
		},
	}, true
}

func borrowInventoryFlag(sym string, md ibkrlib.MarketData, now time.Time) (rpc.MarketEventFlag, bool) {
	if !inventoryReceiptCurrent(&md, now) || md.ShortableShares > borrowTightShares {
		return rpc.MarketEventFlag{}, false
	}
	severity := rpc.MarketEventSeverityWatch
	label := "Borrow tight"
	if md.ShortableShares <= borrowExtremeShares {
		severity = rpc.MarketEventSeverityAct
		label = "Borrow scarce"
	}
	value := float64(md.ShortableShares)
	return rpc.MarketEventFlag{
		ID:         rpc.MarketEventBorrowInventoryTight,
		Symbol:     sym,
		Label:      label,
		Status:     rpc.MarketEventStatusActive,
		Severity:   severity,
		Role:       rpc.MarketEventRoleProposalModifier,
		Source:     "IBKR generic tick 236",
		AsOf:       md.ShortableTickAt,
		ObservedAt: now,
		Value:      &value,
		Unit:       "shares",
		Details:    []string{"shortable_shares=" + strconv.FormatInt(md.ShortableShares, 10)},
	}, true
}

func inventoryReceiptCurrent(md *ibkrlib.MarketData, now time.Time) bool {
	return md != nil && md.ShortableObserved && md.ShortableShares >= 0 && !md.ShortableTickAt.IsZero() && !md.ShortableTickAt.After(now) && now.Sub(md.ShortableTickAt) < inventoryMaxAge
}

// readBorrowInventory owns receipt reuse and absence backoff. The transport
// callbacks borrow a subscription only for the bounded probe; releasing it
// does not erase a still-valid receipt. Nothing is restored as current on boot.
// Names in unquoted expect no market data: they are neither probed nor counted
// as missing, and the notes report them as not expected.
func (c *Cache) readBorrowInventory(ctx context.Context, symbols, unquoted []string, binding ibkrlib.ConnectorSessionBinding, res *rpc.MarketEventsResult, current func() bool, peek func(string) *ibkrlib.MarketData, probe func(context.Context, string) (*ibkrlib.MarketData, error)) rpc.SourceHealth {
	notExpected := 0
	symbols = slices.DeleteFunc(slices.Clone(symbols), func(symbol string) bool {
		if slices.Contains(unquoted, symbol) {
			notExpected++
			return true
		}
		return false
	})
	unknown := func(note string) rpc.SourceHealth {
		return sourceHealth("borrow_inventory", rpc.SourceStatusUnknown, time.Time{}, c.now().UTC(), inventoryMaxAge, "low", []string{note})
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
	ibkrpoll.RunBounded(jobs, borrowPollWorkers, func(i int) {
		if ctx.Err() != nil || !current() {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, borrowPollBudget)
		defer cancel()
		md, err := probe(probeCtx, symbols[i])
		if ctx.Err() != nil || !current() {
			return
		}
		at := c.now().UTC()
		if inventoryReceiptCurrent(md, at) {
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
	health := sourceHealth("borrow_inventory", status, reading.oldest, now, inventoryMaxAge, confidence, notes)
	c.scheduleBorrowRetry(&health, symbols, observations, now)
	return health
}

// retireBorrowReceipts drops every receipt and absence of an earlier session,
// and those past their age.
func (c *Cache) retireBorrowReceipts(binding ibkrlib.ConnectorSessionBinding, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shortableBinding != binding {
		c.shortableBinding = binding
		c.shortableAbsent, c.shortableReceipts = nil, nil
	}
	for symbol, at := range c.shortableAbsent {
		if at.After(now) || now.Sub(at) >= shortableAbsentRetry {
			delete(c.shortableAbsent, symbol)
		}
	}
	for symbol, rec := range c.shortableReceipts {
		if rec.AsOf.After(now) || now.Sub(rec.AsOf) >= inventoryMaxAge {
			delete(c.shortableReceipts, symbol)
		}
	}
}

// recallBorrowReceipts returns the current receipt of each symbol that has
// one, the indexes still to probe up to the cache limit, and how many symbols
// are in absence backoff.
func (c *Cache) recallBorrowReceipts(symbols []string, now time.Time, peek func(string) *ibkrlib.MarketData) (probes []*ibkrlib.MarketData, jobs []int, skipped int) {
	probes = make([]*ibkrlib.MarketData, len(symbols))
	jobs = make([]int, 0, min(len(symbols), inventoryCacheLimit))
	for i, sym := range symbols {
		// A newly arrived tick outranks a previous negative probe, including
		// one received by another active subscription during its backoff.
		if md := peek(sym); inventoryReceiptCurrent(md, now) {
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
		if len(jobs) < inventoryCacheLimit {
			jobs = append(jobs, i)
		}
	}
	return probes, jobs, skipped
}

// borrowInventoryReading is the current receipts of one read by symbol, the
// flags they raise and the oldest and newest tick among them.
type borrowInventoryReading struct {
	records        map[string]borrowInventoryRecord
	flags          []rpc.MarketEventFlag
	oldest, newest time.Time
}

// collectBorrowInventory keeps the receipts that are still current.
func collectBorrowInventory(symbols []string, probes []*ibkrlib.MarketData, now time.Time) borrowInventoryReading {
	r := borrowInventoryReading{records: make(map[string]borrowInventoryRecord)}
	for i, md := range probes {
		if !inventoryReceiptCurrent(md, now) {
			continue
		}
		sym := symbols[i]
		r.records[sym] = borrowInventoryRecord{Symbol: sym, ShortableShares: md.ShortableShares, AsOf: md.ShortableTickAt, DataType: md.DataType, Delayed: md.IsDelayed}
		if r.oldest.IsZero() || md.ShortableTickAt.Before(r.oldest) {
			r.oldest = md.ShortableTickAt
		}
		if r.newest.IsZero() || md.ShortableTickAt.After(r.newest) {
			r.newest = md.ShortableTickAt
		}
		if flag, ok := borrowInventoryFlag(sym, *md, now); ok {
			r.flags = append(r.flags, flag)
		}
	}
	return r
}

// borrowReceiptsDiffer reports a record the retained receipts lack or hold
// with other values.
func (c *Cache) borrowReceiptsDiffer(observations map[string]borrowInventoryRecord) bool {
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
func (c *Cache) keepBorrowReceipts(observations map[string]borrowInventoryRecord, binding ibkrlib.ConnectorSessionBinding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shortableBinding != binding {
		return
	}
	if c.shortableReceipts == nil {
		c.shortableReceipts = make(map[string]borrowInventoryRecord)
	}
	for sym, rec := range observations {
		delete(c.shortableAbsent, sym)
		if _, exists := c.shortableReceipts[sym]; exists || len(c.shortableReceipts) < inventoryCacheLimit {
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
func (c *Cache) scheduleBorrowRetry(health *rpc.SourceHealth, symbols []string, observations map[string]borrowInventoryRecord, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sym := range symbols {
		if _, observed := observations[sym]; observed {
			continue
		}
		if at, absent := c.shortableAbsent[sym]; absent && !at.After(now) {
			next := at.Add(shortableAbsentRetry)
			if now.Before(next) && (health.NextAttempt == nil || next.Before(*health.NextAttempt)) {
				health.NextAttempt = &next
			}
		}
	}
}

func inventoryRecordData(rec borrowInventoryRecord) *ibkrlib.MarketData {
	return &ibkrlib.MarketData{ShortableObserved: true, ShortableShares: rec.ShortableShares, ShortableTickAt: rec.AsOf, DataType: rec.DataType, IsDelayed: rec.Delayed}
}
