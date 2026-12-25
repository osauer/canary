// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func TestPreviewTokenRedemptionHasOneWinnerAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "authority", "daemon.db")
	authority, err := corestore.Open(ctx, corestore.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("open authority: %v", err)
	}
	journal := NewOrderJournalStore(filepath.Join(t.TempDir(), "legacy.jsonl"))
	if err := journal.UseCoreStore(authority); err != nil {
		t.Fatalf("attach authority: %v", err)
	}
	head, err := authority.AuthorityHead(ctx)
	if err != nil {
		t.Fatalf("authority head: %v", err)
	}
	const contenders = 24
	results := make(chan error, contenders)
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- journal.StagePreTransmit("one-token", head.AuthorityEpoch, head.SignerGeneration, 1001, corestore.ActionPlace, corestore.OriginAgentCLI, []OrderJournalEvent{{
				At: time.Date(2026, 7, 20, 11, 0, 0, i, time.UTC), Type: OrderJournalEventSendAttempted,
				OrderRef: "one-winner", PreviewTokenID: "one-token", ReservedOrderID: 1001,
				Endpoint: "127.0.0.1:4002", ClientID: 31, Account: "DU123", Mode: "paper",
			}})
		}(i)
	}
	wg.Wait()
	close(results)
	winners, consumed := 0, 0
	for err := range results {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, ErrOrderPreviewTokenAlreadyUsed):
			consumed++
		default:
			t.Fatalf("unexpected contender error: %v", err)
		}
	}
	if winners != 1 || consumed != contenders-1 {
		t.Fatalf("winners=%d consumed=%d, want 1/%d", winners, consumed, contenders-1)
	}
	if err := authority.Close(); err != nil {
		t.Fatalf("close authority: %v", err)
	}
	authority, err = corestore.Open(ctx, corestore.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("reopen authority: %v", err)
	}
	defer authority.Close()
	reopened := NewOrderJournalStore("")
	if err := reopened.UseCoreStore(authority); err != nil {
		t.Fatalf("attach reopened authority: %v", err)
	}
	head, err = authority.AuthorityHead(ctx)
	if err != nil {
		t.Fatalf("reopened head: %v", err)
	}
	err = reopened.StagePreTransmit("one-token", head.AuthorityEpoch, head.SignerGeneration, 1002, corestore.ActionPlace, corestore.OriginAgentCLI, []OrderJournalEvent{{
		At: time.Date(2026, 7, 20, 11, 1, 0, 0, time.UTC), Type: OrderJournalEventSendAttempted,
		OrderRef: "restart-loser", PreviewTokenID: "one-token", ReservedOrderID: 1002,
		Endpoint: "127.0.0.1:7497", ClientID: 44, Account: "DU999", Mode: "paper",
	}})
	if !errors.Is(err, ErrOrderPreviewTokenAlreadyUsed) {
		t.Fatalf("restarted redemption err = %v, want consumed", err)
	}
}
