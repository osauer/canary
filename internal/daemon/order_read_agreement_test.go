// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// orderReadsDisagree journals events one after the other in an empty store
// and reads the orders four ways after each: from the kept fold the new event
// was added to, from that fold again with nothing new, from a journal and a
// cache that hold nothing yet, and by folding every stored event at once. It
// reports the first read that differs from the last of these. A long journal
// is stored in at most 40 steps.
func orderReadsDisagree(store *corestore.Store, events []orderJournalEvent) error {
	journal, kept := newOrderJournalStore(""), &orderReadCache{}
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
			views, eventsByKey := buildOrderViews(stored), buildOrderEventsByKey(stored)
			inferDayOrderExpiry(views, eventsByKey, now)
			fresh := newOrderJournalStore("")
			if err := fresh.UseCoreStore(store); err != nil {
				return err
			}
			for _, read := range []struct {
				name    string
				cache   *orderReadCache
				journal *orderJournalStore
			}{{"the kept fold with new events added", kept, journal}, {"the kept fold read again", kept, journal}, {"a first read", &orderReadCache{}, fresh}} {
				got, err := read.cache.load(read.journal)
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

func orderReadDiffers(got *orderReadProjection, views []rpc.OrderView, eventsByKey orderEventRows, stored []orderJournalEvent, now time.Time) error {
	byKey := func(views []rpc.OrderView) map[string]rpc.OrderView {
		out := map[string]rpc.OrderView{}
		for _, v := range views {
			out[orderViewKey(v)] = v
		}
		return out
	}
	gotViews := got.viewsAt(now)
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
	if len(got.eventsByKey) != len(eventsByKey) {
		return fmt.Errorf("events of %d orders, want %d", len(got.eventsByKey), len(eventsByKey))
	}
	for key := range eventsByKey {
		if have, want := got.eventsByKey.events(key), eventsByKey.events(key); !reflect.DeepEqual(have, want) {
			return fmt.Errorf("events of order %q read\n %+v\nwant\n %+v", key, have, want)
		}
	}
	if have := journalEventsOf(got.rows); !reflect.DeepEqual(have, stored) {
		return fmt.Errorf("the retained events differ from the %d stored ones", len(stored))
	}
	return nil
}

// everyReadOf is buildOrderViews(events), once every other way to read the
// same journal has given the same orders. An event of a fixture that names no
// route or time is stored on a paper route, a second after the one before.
func everyReadOf(t *testing.T, events []orderJournalEvent) []rpc.OrderView {
	t.Helper()
	base := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)
	journaled := make([]orderJournalEvent, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = base.Add(time.Duration(i) * time.Second)
		}
		ev.Endpoint = cmp.Or(ev.Endpoint, "127.0.0.1:4002")
		ev.Account = cmp.Or(ev.Account, "DU1234567")
		ev.Mode = cmp.Or(ev.Mode, "paper")
		journaled[i] = ev
	}
	store := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	defer func() { _ = store.Close() }()
	if err := orderReadsDisagree(store, journaled); err != nil {
		t.Fatal(err)
	}
	return buildOrderViews(events)
}

// The kept fold serves nearly every reader, and only a whole fold is simple
// enough to trust by reading it. Both agree on long journals of working
// orders, on repeated broker reports, and on journals that reuse order ids,
// name an order late, carry DAY orders and attached stops.
func TestEveryReadOfTheOrderJournalAgrees(t *testing.T) {
	t.Parallel()
	t.Run("working orders", func(t *testing.T) { everyReadOf(t, syntheticOrderJournal(2000)) })
	t.Run("repeated reports", func(t *testing.T) { everyReadOf(t, repeatedOrderJournal(200)) })
	for seed := range uint64(24) {
		t.Run(fmt.Sprintf("mixed journal %d", seed), func(t *testing.T) {
			t.Parallel()
			everyReadOf(t, mixedOrderJournal(rand.New(rand.NewPCG(seed, 17)), 40))
		})
	}
}

// Readers share one kept fold while the broker's reports extend the journal.
// Each gets the orders of the events it was given, whole: a reader that saw
// another's half-made fold would see an order without its latest report.
func TestOrderReadCacheServesReadersWhileTheJournalGrows(t *testing.T) {
	t.Parallel()
	store := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	t.Cleanup(func() { _ = store.Close() })
	journal, cache := newOrderJournalStore(""), &orderReadCache{}
	if err := journal.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	events := syntheticOrderJournal(120)
	written := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(written)
		for _, ev := range events {
			if err := journal.Append(ev); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 6 {
		wg.Go(func() {
			for last := false; !last; {
				select {
				case <-written:
					last = true
				default:
				}
				got, err := cache.load(journal)
				if errors.Is(err, errOrderJournalHeadUnstable) && !last {
					continue // the journal grew under each of its three attempts
				}
				if err != nil {
					t.Error(err)
					return
				}
				held := journalEventsOf(got.rows)
				if last && len(held) != len(events) {
					t.Errorf("the last read holds %d events, want %d", len(held), len(events))
				}
				now := events[len(events)-1].At
				if err := orderReadDiffers(got, buildOrderViews(held), buildOrderEventsByKey(held), held, now); err != nil {
					t.Errorf("a read of %d events: %v", len(held), err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// mixedOrderJournal is n events over a few orders on two routes: place and
// change attempts, broker reports in any order, some that name no reference
// or a permanent id only, and entries with an attached stop.
func mixedOrderJournal(r *rand.Rand, n int) []orderJournalEvent {
	base := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)
	statuses := []string{"Submitted", "PreSubmitted", "PendingCancel", "Filled", "Cancelled", "Inactive"}
	events := make([]orderJournalEvent, 0, n)
	for i := range n {
		order := r.IntN(6)
		ev := orderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Account: "DU1234567", ClientID: 15, Mode: "paper",
			Endpoint: []string{"127.0.0.1:4002", "127.0.0.1:7497"}[r.IntN(8)/7], Symbol: "SYNA", SecType: "STK", ConID: 910000 + order, Currency: "USD",
			Action: "SELL", OrderType: "LMT", TIF: []string{"DAY", "GTC"}[order%2], Quantity: 20, LimitPrice: 50 + float64(r.IntN(3))}
		if r.IntN(3) > 0 {
			ev.OrderRef = fmt.Sprintf("ref%d", order)
		}
		if r.IntN(3) > 0 {
			ev.ReservedOrderID = 100 + order + r.IntN(2)*r.IntN(2)
		}
		if r.IntN(2) == 0 {
			ev.PermID = 5000 + order
		}
		attempt := func(kind string, action corestore.ActionKind) {
			ev.Type, ev.ActionKind, ev.AttemptID = kind, action, fmt.Sprintf("%s%d", action, order)
		}
		switch r.IntN(8) {
		case 0:
			attempt(orderJournalEventSendAttempted, corestore.ActionPlace)
		case 1:
			attempt(orderJournalEventSendCompleted, corestore.ActionPlace)
		case 2:
			attempt(orderJournalEventModifyRequested, corestore.ActionModify)
		case 3:
			attempt(orderJournalEventSendCompleted, corestore.ActionModify)
		case 4:
			ev.Type, ev.ErrorCode, ev.Message = orderJournalEventBrokerError, []int{135, 201, 202, 321}[r.IntN(4)], "broker error"
		case 5:
			ev.Type, ev.Status, ev.SendState = orderJournalEventBrokerAcknowledged, "Submitted", orderSendStateBrokerAcknowledged
		default:
			ev.Type, ev.Status = orderJournalEventStatusUpdated, statuses[r.IntN(len(statuses))]
			ev.Filled = float64(r.IntN(3) * 10)
			ev.Remaining = 20 - ev.Filled
		}
		if order == 5 && r.IntN(4) == 0 {
			ev.Action, ev.AttachedStop = "BUY", &rpc.AttachedStockStop{Price: 40}
		}
		if order == 4 && r.IntN(4) == 0 {
			ev.EntryLink, ev.BrokerParentID = &rpc.StockEntryLink{PairRef: "ref5", ParentRef: "ref5", ParentID: 105, EntryQuantity: 20}, new(105)
		}
		events = append(events, ev)
	}
	return events
}
