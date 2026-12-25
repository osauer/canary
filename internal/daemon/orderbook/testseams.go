// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"cmp"
	"fmt"
	"reflect"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Seams for tests in other packages. Production code never calls them.

// JournalRowsForTest retains events as a journal read would, each with a body of
// its own.
func JournalRowsForTest(events ...OrderJournalEvent) OrderJournalRows {
	var rows OrderJournalRows
	for _, ev := range events {
		at := ev.At
		rows = append(rows, timedRow[OrderJournalEvent]{at: at, Body: &ev})
	}
	return rows
}

// OrderRowsForTest retains each order's events as a journal read would.
func OrderRowsForTest(events map[string][]rpc.OrderEvent) OrderEventRows {
	out := OrderEventRows{}
	for key, list := range events {
		for _, ev := range list {
			out[key] = append(out[key], timedRow[rpc.OrderEvent]{at: ev.At, Body: &ev})
		}
	}
	return out
}

// EveryReadForTest is BuildOrderViews(events), once every other way to read
// the same journal has given the same orders (orderReadsDisagree). store is
// empty and takes the events. An event that names no route or time is stored
// on a paper route, a second after the one before.
func EveryReadForTest(store *corestore.Store, events []OrderJournalEvent) ([]rpc.OrderView, error) {
	base := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)
	journaled := make([]OrderJournalEvent, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = base.Add(time.Duration(i) * time.Second)
		}
		ev.Endpoint = cmp.Or(ev.Endpoint, "127.0.0.1:4002")
		ev.Account = cmp.Or(ev.Account, "DU1234567")
		ev.Mode = cmp.Or(ev.Mode, "paper")
		journaled[i] = ev
	}
	if err := orderReadsDisagree(store, journaled); err != nil {
		return nil, err
	}
	return BuildOrderViews(events), nil
}

// orderReadsDisagree journals events one after the other in an empty store
// and reads the orders four ways after each: from the kept fold the new event
// was added to, from that fold again with nothing new, from a journal and a
// cache that hold nothing yet, and by folding every stored event at once. It
// reports the first read that differs from the last of these. A long journal
// is stored in at most 40 steps.
func orderReadsDisagree(store *corestore.Store, events []OrderJournalEvent) error {
	journal, kept := NewOrderJournalStore(""), &OrderReadCache{}
	if err := journal.UseCoreStore(store); err != nil {
		return err
	}
	step := max(1, (len(events)+39)/40)
	for from := 0; from < len(events); from += step {
		to := min(from+step, len(events))
		if err := journal.AppendAll(events[from:to]); err != nil {
			return fmt.Errorf("journal events %d to %d: %w", from, to, err)
		}
		stored, err := journal.LoadEvents(0)
		if err != nil {
			return err
		}
		if len(stored) != to {
			return fmt.Errorf("the journal holds %d events, want %d", len(stored), to)
		}
		// An hour after the newest event, and long after a DAY order's session.
		for _, now := range []time.Time{stored[to-1].At.Add(time.Hour), stored[to-1].At.Add(240 * time.Hour)} {
			views, eventsByKey := BuildOrderViews(stored), BuildOrderEventsByKey(stored)
			InferDayOrderExpiry(views, eventsByKey, now)
			fresh := NewOrderJournalStore("")
			if err := fresh.UseCoreStore(store); err != nil {
				return err
			}
			for _, read := range []struct {
				name    string
				cache   *OrderReadCache
				journal *OrderJournalStore
			}{{"the kept fold with new events added", kept, journal}, {"the kept fold read again", kept, journal}, {"a first read", &OrderReadCache{}, fresh}} {
				got, err := read.cache.Load(read.journal)
				if err != nil {
					return fmt.Errorf("%s: %w", read.name, err)
				}
				if err := orderReadDiffers(got, views, eventsByKey, stored, now); err != nil {
					return fmt.Errorf("after %d events, %s: %w", to, read.name, err)
				}
			}
		}
	}
	return nil
}

func orderReadDiffers(got *OrderReadProjection, views []rpc.OrderView, eventsByKey OrderEventRows, stored []OrderJournalEvent, now time.Time) error {
	byKey := func(views []rpc.OrderView) map[string]rpc.OrderView {
		out := map[string]rpc.OrderView{}
		for _, v := range views {
			out[OrderViewKey(v)] = v
		}
		return out
	}
	gotViews := got.ViewsAt(now)
	if len(gotViews) != len(views) {
		return fmt.Errorf("%d orders, want %d", len(gotViews), len(views))
	}
	for i := range views {
		if !gotViews[i].UpdatedAt.Equal(views[i].UpdatedAt) {
			return fmt.Errorf("order %d of the list was updated %s, want %s", i, gotViews[i].UpdatedAt, views[i].UpdatedAt)
		}
	}
	gotByKey := byKey(gotViews)
	for key, want := range byKey(views) {
		if have, ok := gotByKey[key]; !ok || !reflect.DeepEqual(have, want) {
			return fmt.Errorf("order %q reads\n %+v\nwant\n %+v", key, have, want)
		}
	}
	if len(got.EventsByKey) != len(eventsByKey) {
		return fmt.Errorf("events of %d orders, want %d", len(got.EventsByKey), len(eventsByKey))
	}
	for key := range eventsByKey {
		if have, want := got.EventsByKey.Events(key), eventsByKey.Events(key); !reflect.DeepEqual(have, want) {
			return fmt.Errorf("events of order %q read\n %+v\nwant\n %+v", key, have, want)
		}
	}
	if have := JournalEventsOf(got.Rows); !reflect.DeepEqual(have, stored) {
		return fmt.Errorf("the retained events differ from the %d stored ones", len(stored))
	}
	return nil
}
