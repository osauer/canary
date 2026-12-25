// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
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
type orderReadCache struct {
	mu         sync.Mutex
	store      *corestore.Store
	head       corestore.AuthorityHead
	projection *orderReadProjection
	// folded is how many events of the history origin names state holds: a
	// newer journal folds only what was appended since (a broker order frame
	// appends one event and the next frame reads the journal).
	folded int
	origin *historyOrigin
	// state is the fold of events, kept so appended events fold into their
	// own orders (orderReadState).
	state *orderReadState
}

type orderReadProjection struct {
	rows        orderJournalRows
	views       []rpc.OrderView
	eventsByKey orderEventRows
	lastEvent   string
}

func (s *Server) loadOrderReadProjection() (*orderReadProjection, error) {
	if s == nil || s.orders.orderJournal == nil {
		return nil, fmt.Errorf("%w: %w", ErrTradingDisabled, errOrderJournalAbsent)
	}
	return s.orders.orderReads.load(s.orders.orderJournal)
}

// load is the journal folded as it stands now: the kept fold when no order
// event came since, that fold with the new events added, or a full fold.
func (c *orderReadCache) load(journal *orderJournalStore) (*orderReadProjection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx := context.Background()
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(orderJournalHeadSettle)
		}
		store, err := journal.coreStore()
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
			history, err := journal.readHistory(ctx)
			if err != nil {
				return nil, err
			}
			after, err := store.AuthorityHead(ctx)
			if err != nil {
				return nil, err
			}
			current, err := journal.coreStore()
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
				next, ok = c.state.apply(journalEventsOf(history.rows[c.folded:]))
			}
			if !ok {
				next = newOrderReadState(journalEventsOf(history.rows))
			}
			c.state, c.folded, c.origin = next, len(history.rows), history.origin
			c.projection = &orderReadProjection{rows: history.rows, views: next.views, eventsByKey: next.eventsBy}
			if len(history.rows) > 0 {
				last := journalEventOf(history.rows[len(history.rows)-1])
				if !last.At.IsZero() {
					c.projection.lastEvent = fmt.Sprintf("%s %s at %s", last.Type, orderJournalEventLabel(last), last.At.Format(time.RFC3339))
				}
			}
		}
		c.head = before
		return c.projection, nil
	}
	return nil, errOrderJournalHeadUnstable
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
func (p *orderReadProjection) viewsAt(now time.Time) []rpc.OrderView {
	views := p.journaledViews()
	inferDayOrderExpiry(views, p.eventsByKey, now)
	return views
}

// journaledViews is what the journal alone says of each order, without the
// inference that an old DAY order has expired. Checks that decide whether an
// order may be sent read this: an inferred expiry is no broker evidence.
func (p *orderReadProjection) journaledViews() []rpc.OrderView {
	views := slices.Clone(p.views)
	for i := range views {
		views[i].Trail = cloneTrailSpec(views[i].Trail)
	}
	return views
}

// orderJournalRead is the order journal at one frontier: its events, and the
// orders they fold into.
type orderJournalRead struct {
	rows  orderJournalRows
	views []rpc.OrderView
}

// readOrderJournal reads the journal for a check that decides on an order. It
// shares the kept fold; while other writers keep the store's head moving it
// folds the events itself rather than fail.
func (s *Server) readOrderJournal() (orderJournalRead, error) {
	projection, err := s.loadOrderReadProjection()
	if errors.Is(err, errOrderJournalHeadUnstable) {
		history, err := s.orders.orderJournal.readHistory(context.Background())
		if err != nil {
			return orderJournalRead{}, err
		}
		return orderJournalRead{rows: history.rows, views: buildOrderViews(journalEventsOf(history.rows))}, nil
	}
	if err != nil {
		return orderJournalRead{}, err
	}
	return orderJournalRead{rows: projection.rows, views: projection.journaledViews()}, nil
}

func (s *Server) orderHealthSnapshot() ([]rpc.OrderView, string, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return nil, "", err
	}
	return projection.viewsAt(s.orderNow()), projection.lastEvent, nil
}
