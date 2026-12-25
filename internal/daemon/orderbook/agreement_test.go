// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// everyRead is BuildOrderViews(events), once every other way to read the same
// journal has given the same orders.
func everyRead(t *testing.T, events []OrderJournalEvent) []rpc.OrderView {
	t.Helper()
	store, err := openTestJournal(t).CoreStore()
	if err != nil {
		t.Fatal(err)
	}
	views, err := EveryReadForTest(store, events)
	if err != nil {
		t.Fatal(err)
	}
	return views
}

// The kept fold serves nearly every reader, and only a whole fold is simple
// enough to trust by reading it. Both agree on long journals of working
// orders, on repeated broker reports, and on journals that reuse order ids,
// name an order late, carry DAY orders and attached stops.
func TestEveryReadOfTheOrderJournalAgrees(t *testing.T) {
	t.Parallel()
	t.Run("working orders", func(t *testing.T) { everyRead(t, syntheticOrderJournal(2000)) })
	t.Run("repeated reports", func(t *testing.T) { everyRead(t, repeatedStopJournal(200)) })
	for seed := range uint64(24) {
		t.Run(fmt.Sprintf("mixed journal %d", seed), func(t *testing.T) {
			t.Parallel()
			everyRead(t, mixedOrderJournal(rand.New(rand.NewPCG(seed, 17)), 40))
		})
	}
}

// Readers share one kept fold while the broker's reports extend the journal.
// Each gets the orders of the events it was given, whole: a reader that saw
// another's half-made fold would see an order without its latest report.
func TestOrderReadCacheServesReadersWhileTheJournalGrows(t *testing.T) {
	t.Parallel()
	journal, cache := openTestJournal(t), &OrderReadCache{}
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
				got, err := cache.Load(journal)
				if errors.Is(err, ErrOrderJournalHeadUnstable) && !last {
					continue // the journal grew under each of its three attempts
				}
				if err != nil {
					t.Error(err)
					return
				}
				held := JournalEventsOf(got.Rows)
				if last && len(held) != len(events) {
					t.Errorf("the last read holds %d events, want %d", len(held), len(events))
				}
				now := events[len(events)-1].At
				if err := orderReadDiffers(got, BuildOrderViews(held), BuildOrderEventsByKey(held), held, now); err != nil {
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
func mixedOrderJournal(r *rand.Rand, n int) []OrderJournalEvent {
	base := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)
	statuses := []string{"Submitted", "PreSubmitted", "PendingCancel", "Filled", "Cancelled", "Inactive"}
	events := make([]OrderJournalEvent, 0, n)
	for i := range n {
		order := r.IntN(6)
		ev := OrderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Account: "DU1234567", ClientID: 15, Mode: "paper",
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
			attempt(OrderJournalEventSendAttempted, corestore.ActionPlace)
		case 1:
			attempt(OrderJournalEventSendCompleted, corestore.ActionPlace)
		case 2:
			attempt(OrderJournalEventModifyRequested, corestore.ActionModify)
		case 3:
			attempt(OrderJournalEventSendCompleted, corestore.ActionModify)
		case 4:
			ev.Type, ev.ErrorCode, ev.Message = OrderJournalEventBrokerError, []int{135, 201, 202, 321}[r.IntN(4)], "broker error"
		case 5:
			ev.Type, ev.Status, ev.SendState = OrderJournalEventBrokerAcknowledged, "Submitted", OrderSendStateBrokerAcknowledged
		default:
			ev.Type, ev.Status = OrderJournalEventStatusUpdated, statuses[r.IntN(len(statuses))]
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
