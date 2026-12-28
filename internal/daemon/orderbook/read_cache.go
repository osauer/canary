// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Order readers reuse only the pure fold of the append-only order journal.
// Every read checks storage authority; scope and DAY expiry are applied anew.
// Execution and reconciliation continue to use their existing fenced reads.
type OrderReadCache struct {
	mu         sync.Mutex
	store      *corestore.Store
	head       corestore.AuthorityHead
	projection *OrderReadProjection
	// folded is how many events of the history origin names state holds: a
	// newer journal folds only what was appended since (a broker order frame
	// appends one event and the next frame reads the journal).
	folded int
	origin *historyOrigin
	trims  int64 // the history's
	// state is the fold of events, kept so appended events fold into their
	// own orders (orderReadState).
	state *orderReadState
}

type OrderReadProjection struct {
	Rows        OrderJournalRows
	views       []rpc.OrderView
	EventsByKey OrderEventRows
	LastEvent   string
	// Head is the event sequence the projection stands for: it holds every
	// order event up to it and none after. A caller that acts on what it read
	// passes it to a check that the journal still ends there.
	Head int64
}

// Load is the journal folded as it stands now: the kept fold when no order
// event came or was trimmed since, that fold with the new events added, or a
// full fold.
// Writers never make it fail: events that land during the read leave Head at
// the last order event the read holds.
func (c *OrderReadCache) Load(journal *OrderJournalStore) (*OrderReadProjection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx := context.Background()
	store, err := journal.CoreStore()
	if err != nil {
		return nil, err
	}
	now, err := store.AuthorityHead(ctx)
	if err != nil {
		return nil, err
	}
	reuse := false
	if c.store == store && c.trims == journal.trims.Load() {
		if reuse, err = orderReadHistoryUnchanged(ctx, store, c.head, now); err != nil {
			return nil, err
		}
	}
	if reuse {
		c.head = now
		return c.projection.at(now), nil
	}
	history, err := journal.ReadHistory(ctx)
	if err != nil {
		return nil, err
	}
	head := corestore.AuthorityHead{AuthorityEpoch: history.epoch, LastEventSeq: history.seq}
	if now, err = history.store.AuthorityHead(ctx); err != nil {
		return nil, err
	}
	// Other producers share the store's sequence. While only they moved it,
	// the history still stands for the newest head.
	unchanged, err := orderReadHistoryUnchanged(ctx, history.store, head, now)
	if err != nil {
		return nil, err
	}
	if unchanged {
		head = now
	}
	next, ok := (*orderReadState)(nil), false
	if c.state != nil && c.origin == history.origin {
		next, ok = c.state.apply(JournalEventsOf(history.Rows[c.folded:]))
	}
	if !ok {
		next = newOrderReadState(JournalEventsOf(history.Rows))
	}
	c.store, c.head = history.store, head
	c.state, c.folded, c.origin, c.trims = next, len(history.Rows), history.origin, history.trims
	c.projection = &OrderReadProjection{Rows: history.Rows, views: next.views, EventsByKey: next.eventsBy}
	if len(history.Rows) > 0 {
		last := journalEventOf(history.Rows[len(history.Rows)-1])
		if !last.At.IsZero() {
			c.projection.LastEvent = fmt.Sprintf("%s %s at %s", last.Type, orderJournalEventLabel(last), last.At.Format(time.RFC3339))
		}
	}
	return c.projection.at(head), nil
}

// at is the same fold standing for head.
func (p *OrderReadProjection) at(head corestore.AuthorityHead) *OrderReadProjection {
	out := *p
	out.Head = head.LastEventSeq
	return &out
}

func orderReadHistoryUnchanged(ctx context.Context, store *corestore.Store, before, after corestore.AuthorityHead) (bool, error) {
	if before.AuthorityEpoch != after.AuthorityEpoch || after.LastEventSeq < before.LastEventSeq {
		return false, nil
	}
	if before.LastEventSeq == after.LastEventSeq {
		return true, nil
	}
	// Other observation producers share the global head. An indexed one-row
	// probe avoids replaying orders when only those producers changed it.
	newOrders, err := store.LoadOrderEvents(ctx, corestore.OrderQuery{AfterEventSeq: before.LastEventSeq, Limit: 1})
	return len(newOrders) == 0, err
}

// Returned views and trailing-stop terms belong to the caller. The retained
// fold and its event map are immutable, including across broker reconciliation.
func (p *OrderReadProjection) ViewsAt(now time.Time) []rpc.OrderView {
	views := p.JournaledViews()
	InferDayOrderExpiry(views, now)
	return views
}

// JournaledViews is what the journal alone says of each order, without the
// inference that an old DAY order has expired. Checks that decide whether an
// order may be sent read this: an inferred expiry is no broker evidence.
func (p *OrderReadProjection) JournaledViews() []rpc.OrderView {
	views := slices.Clone(p.views)
	for i := range views {
		views[i].Trail = CloneTrailSpec(views[i].Trail)
	}
	return views
}

// OrderJournalRead is the order journal at one frontier: its events, and the
// orders they fold into.
type OrderJournalRead struct {
	Rows  OrderJournalRows
	Views []rpc.OrderView
}
