// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
)

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load location %q: %v", name, err)
	}
	return loc
}

func markoutET(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", value, mustLocation(t, "America/New_York"))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func markoutFill(at time.Time, orderRef, execID string) orderbook.OrderJournalEvent {
	return orderbook.OrderJournalEvent{
		Version: 1, At: at, Type: orderbook.OrderJournalEventStatusUpdated, Status: "Execution",
		OrderRef: orderRef, PreviewTokenID: "tok-" + orderRef, ReservedOrderID: 41, ClientID: 15, PermID: 7001,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: "paper",
		Symbol: "SYNX", SecType: "STK", ConID: 9001, Exchange: "SMART", Currency: "USD",
		Action: "BUY", Quantity: 100, Filled: 100, ExecID: execID, ExecShares: 100, ExecSide: "BOT", LastFillPrice: 10,
		ExecTime: at.UTC().Format("20060102-15:04:05"),
	}
}

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// within waits for one value on ch, failing the test instead of hanging when
// the expected step never happens.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
	}
	t.Fatalf("timed out waiting for %s", what)
	var zero T
	return zero
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openStore(t *testing.T, path string) *corestore.Store {
	t.Helper()
	core, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	return core
}

// blockingStore parks every read and write until released.
type blockingStore struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingStore) wait(ctx context.Context) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingStore) LoadSetupCoverage(ctx context.Context, _ string) (corestore.StateDocument, bool, error) {
	return corestore.StateDocument{}, false, b.wait(ctx)
}

func (b *blockingStore) SaveSetupCoverage(ctx context.Context, _ string, _ []byte) (corestore.StateDocument, error) {
	return corestore.StateDocument{}, b.wait(ctx)
}

func (b *blockingStore) ListSetupCoverageSessions(context.Context) ([]string, error) {
	return nil, nil
}
