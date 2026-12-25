// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestFillQuoteCapturedDuringUnavailableStoreRetriesOriginalPayload(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fail := false
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db"), CommitObserver: func(corestore.AuthorityHead) error {
		if fail {
			return errors.New("synthetic watermark outage")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rt, err := fillquotes.Open[*orderPreviewBrokerAuthority](t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		now:    func() time.Time { return fillQuoteTestAt },
		logger: NewLogger(nil, "error"),
		accounts: accountRuntime{
			fillQuotes: rt,
		},
	}
	quotes, fxReads := 0, 0
	srv.testSeams.fillQuoteForTest = func(context.Context, rpc.ContractParams, time.Duration) (fillquotes.Read, error) {
		quotes++
		return fillquotes.Read{Bid: new(1.2), Ask: new(1.3), DataType: rpc.MarketDataLive, QuoteAt: fillQuoteTestAt}, nil
	}
	srv.testSeams.fillQuoteFXForTest = func(context.Context, string) (string, *float64, string, string) {
		fxReads++
		return "USD", new(0.88), "original synthetic fx", ""
	}
	fail = true
	_, err = store.AppendObservation(t.Context(), corestore.ObservationInput{ScopeKey: "synthetic-other", Kind: "outage", Source: "test", ObservedAt: fillQuoteTestAt, ContentType: "application/json", Payload: []byte(`{}`)})
	if err == nil || store.Health().Ready {
		t.Fatal("outage fixture did not suspend writes")
	}
	fill := fillquotes.FromJournal(fillQuoteTestJournalFill("synthetic-before-commit-retry"), rpc.FillQuoteSourceCanary)
	if !rt.Enqueue(fill) {
		t.Fatal("enqueue")
	}
	srv.captureQueuedFillQuotes(t.Context())
	if rt.PendingForTest() != 1 || len(rt.List(fill.Account, "paper")) != 0 {
		t.Fatal("must retain unconfirmed payload privately")
	}
	fail = false
	ok, err := store.RecoverTransientHeadWatermark(t.Context())
	if err != nil || !ok {
		t.Fatalf("recovery %v %v", ok, err)
	}
	srv.captureQueuedFillQuotes(t.Context())
	srv.captureQueuedFillQuotes(t.Context())
	records := rt.List(fill.Account, "paper")
	rows, err := store.ListObservations(t.Context(), corestore.ObservationQuery{ScopeKey: "fill-quotes", Kind: "fill_quote", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("records=%d durable=%d quote reads=%d FX reads=%d pending=%d", len(records), len(rows), quotes, fxReads, rt.PendingForTest())
	if len(records) != 1 || len(rows) != 1 || quotes != 1 || fxReads != 1 || rt.PendingForTest() != 0 {
		t.Fatal("recovery must commit the original payload once")
	}
	if records[0].Quote.Bid == nil || *records[0].Quote.Bid != 1.2 || records[0].FXRate == nil || *records[0].FXRate != 0.88 || records[0].FXSource != "original synthetic fx" {
		t.Fatal("original quote or FX payload changed")
	}
}
