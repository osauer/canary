// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// An order read answers while the store is being written: the regime, the
// alerts and the orders share one event sequence, and a busy session moves it
// without a pause. What it answers is exact for the head it names: every order
// event up to there and none after.
func TestOrderReadsAnswerWhileTheJournalIsWritten(t *testing.T) {
	for name, orders := range map[string]bool{"other producers": false, "order events": true} {
		t.Run(name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			journal := srv.orders.orderJournal
			store, err := journal.CoreStore()
			if err != nil {
				t.Fatal(err)
			}
			events := repeatedOrderJournal(4_000)
			if err := journal.AppendAll(events[:2_000]); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				for i := 0; ctx.Err() == nil; i++ {
					var err error
					if orders && 2_000+i < len(events) {
						err = journal.Append(events[2_000+i])
					} else {
						_, err = store.AppendEvents(context.Background(), []corestore.EventInput{{ScopeKey: stateio.DaemonStateScope, EventKey: fmt.Sprintf("busy:%s:%d", name, i),
							Type: "synthetic_observation", Action: coreEventActionUpdate, Origin: "test", OccurredAt: time.Now(), PayloadJSON: []byte(`{}`)}})
					}
					if err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			for range 60 {
				if _, _, _, err := srv.loadOrderViewsReconciledWithHealth(t.Context()); err != nil {
					t.Errorf("order read beside a writer: %v", err)
					break
				}
				read, err := srv.loadOrderReadProjection()
				if err != nil {
					t.Errorf("order read beside a writer: %v", err)
					break
				}
				if held, want := len(read.Rows), orderEventsThrough(t, store, read.Head); held != want {
					t.Errorf("the read holds %d order events and names head %d, which has %d", held, read.Head, want)
					break
				}
			}
			stop()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func orderEventsThrough(t *testing.T, store *corestore.Store, head int64) int {
	t.Helper()
	n, after := 0, int64(0)
	for {
		page, err := store.LoadOrderEvents(t.Context(), corestore.OrderQuery{AfterEventSeq: after, Limit: 5_000})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page {
			if r.EventSeq > head {
				return n
			}
			n, after = n+1, r.EventSeq
		}
		if len(page) < 5_000 {
			return n
		}
	}
}
