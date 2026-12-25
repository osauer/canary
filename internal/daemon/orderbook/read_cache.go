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
	// state is the fold of events, kept so appended events fold into their
	// own orders (orderReadState).
	state *orderReadState
}

type OrderReadProjection struct {
	Rows        OrderJournalRows
	views       []rpc.OrderView
	EventsByKey OrderEventRows
	LastEvent   string
}

// load is the journal folded as it stands now: the kept fold when no order
// event came since, that fold with the new events added, or a full fold.
func (c *OrderReadCache) Load(journal *OrderJournalStore) (*OrderReadProjection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx := context.Background()
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(OrderJournalHeadSettle)
		}
		store, err := journal.CoreStore()
		if err != nil {
			return nil, err
		}
		before, err := store.AuthorityHead(ctx)
		if err != nil {
			return nil, err
		}
		reuse := false
		if c.store == store {
			reuse, err = orderReadHistoryUnchanged(ctx, store, c.head, before)
			if err != nil {
				return nil, err
			}
		}
		if !reuse {
			history, err := journal.ReadHistory(ctx)
			if err != nil {
				return nil, err
			}
			after, err := store.AuthorityHead(ctx)
			if err != nil {
				return nil, err
			}
			current, err := journal.CoreStore()
			if err != nil {
				return nil, err
			}
			stable, err := orderReadHistoryUnchanged(ctx, store, before, after)
			if err != nil {
				return nil, err
			}
			if current != store || !stable {
				c.state = nil
				continue
			}
			before = after
			c.store = store
			next, ok := (*orderReadState)(nil), false
			if c.state != nil && c.origin == history.origin {
				next, ok = c.state.apply(JournalEventsOf(history.Rows[c.folded:]))
			}
			if !ok {
				next = newOrderReadState(JournalEventsOf(history.Rows))
			}
			c.state, c.folded, c.origin = next, len(history.Rows), history.origin
			c.projection = &OrderReadProjection{Rows: history.Rows, views: next.views, EventsByKey: next.eventsBy}
			if len(history.Rows) > 0 {
				last := journalEventOf(history.Rows[len(history.Rows)-1])
				if !last.At.IsZero() {
					c.projection.LastEvent = fmt.Sprintf("%s %s at %s", last.Type, orderJournalEventLabel(last), last.At.Format(time.RFC3339))
				}
			}
		}
		c.head = before
		return c.projection, nil
	}
	return nil, ErrOrderJournalHeadUnstable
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
	InferDayOrderExpiry(views, p.EventsByKey, now)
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
