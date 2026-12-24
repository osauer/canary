// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/rpc"
)

// Order readers reuse only the pure fold of the append-only order journal.
// Every read checks storage authority; scope and DAY expiry are applied anew.
// Execution and reconciliation continue to use their existing fenced reads.
type orderReadCache struct {
	mu         sync.Mutex
	store      *corestore.Store
	head       corestore.AuthorityHead
	projection *orderReadProjection
	// events are the decoded order events through eventsSeq, for the store
	// and authority epoch the cache read them in: a newer journal decodes
	// only what was appended since, never the whole journal again (a broker
	// order frame appends one event and the next frame reads the journal).
	events    []timedRow[orderJournalEvent]
	eventsSeq int64
	epoch     string
	// state is the fold of events, kept so appended events fold into their
	// own orders (orderReadState).
	state *orderReadState
}

type orderReadProjection struct {
	views       []rpc.OrderView
	eventsByKey orderEventRows
	lastEvent   string
}

func (s *Server) loadOrderReadProjection() (*orderReadProjection, error) {
	if s == nil || s.orders.orderJournal == nil {
		return nil, fmt.Errorf("%w: order journal is unavailable", ErrTradingDisabled)
	}
	c := &s.orders.orderReads
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx := context.Background()
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(orderJournalHeadSettle)
		}
		store, err := s.orders.orderJournal.coreStore()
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
			var added []orderJournalEvent
			incremental := c.store == store && c.epoch == before.AuthorityEpoch && c.events != nil && c.state != nil
			if incremental {
				// The journal is append-only within one authority epoch.
				var seq int64
				added, seq, err = s.orders.orderJournal.loadEventsAfter(c.eventsSeq)
				if err != nil {
					return nil, err
				}
				for _, ev := range added {
					c.events = appendJournalRow(c.events, ev)
				}
				c.eventsSeq = seq
			} else {
				rows := []timedRow[orderJournalEvent]{}
				seq, err := s.orders.orderJournal.eachEventAfter(0, func(ev orderJournalEvent) {
					rows = appendJournalRow(rows, ev)
				})
				if err != nil {
					return nil, err
				}
				c.events, c.eventsSeq, c.epoch = rows, seq, before.AuthorityEpoch
			}
			after, err := store.AuthorityHead(ctx)
			if err != nil {
				return nil, err
			}
			current, err := s.orders.orderJournal.coreStore()
			if err != nil {
				return nil, err
			}
			stable, err := orderReadHistoryUnchanged(ctx, store, before, after)
			if err != nil {
				return nil, err
			}
			if current != store || !stable {
				c.events, c.eventsSeq, c.state = nil, 0, nil
				continue
			}
			before = after
			c.store = store
			next, ok := (*orderReadState)(nil), false
			if incremental {
				next, ok = c.state.apply(added)
			}
			if !ok {
				next = newOrderReadState(journalEventsOf(c.events))
			}
			c.state = next
			c.projection = &orderReadProjection{views: next.views, eventsByKey: next.eventsBy}
			if len(c.events) > 0 {
				last := journalEventOf(c.events[len(c.events)-1])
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
	views := slices.Clone(p.views)
	for i := range views {
		views[i].Trail = cloneTrailSpec(views[i].Trail)
	}
	inferDayOrderExpiry(views, p.eventsByKey, now)
	return views
}

func (s *Server) orderHealthSnapshot() ([]rpc.OrderView, string, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return nil, "", err
	}
	return projection.viewsAt(s.orderNow()), projection.lastEvent, nil
}
