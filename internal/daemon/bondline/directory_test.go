// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Synthetic bill identifiers with valid check digits; none names a real
// security.
const (
	synthCUSIP35 = "912797ZZ3"
	synthCUSIP60 = "912797ZY6"
	synthCUSIP90 = "912797ZX8"
	synthDEBill  = "DE000BU0ZZ19"
	synthDEBill2 = "DE000BU0ZZ27"
	synthFRBill  = "FR0128ZZZZ13"
	synthGBBill  = "GB00ZZZZZZ11"
)

func testNow() time.Time { return time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC) }

// The directory asks the gateway once per request per day, retries a
// failure after ten minutes, and lets a slow lookup finish detached.
func TestBondDirectoryCachesAndDetaches(t *testing.T) {
	now := testNow()
	var calls atomic.Int32
	release := make(chan struct{})
	dir := &Directory{now: func() time.Time { return now }}
	dir.fetch = FetchForTest(func(_ context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
		calls.Add(1)
		if r.ID == synthCUSIP60 {
			<-release
		}
		if r.ID == synthCUSIP90 {
			return nil, ibkrlib.ErrContractNoDefinition
		}
		return []ibkrlib.BondContractDetails{LineForTest(7300, r.ID, r.Currency, now.AddDate(0, 0, 35))}, nil
	})
	req := ibkrlib.BondContractRequest{IDType: "CUSIP", ID: synthCUSIP35, Currency: "USD"}
	for range 3 {
		if lines, err := dir.Lookup(context.Background(), req, time.Second); err != nil || len(lines) != 1 {
			t.Fatalf("lookup = %v %v", lines, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
	failing := ibkrlib.BondContractRequest{IDType: "CUSIP", ID: synthCUSIP90, Currency: "USD"}
	_, _ = dir.Lookup(context.Background(), failing, time.Second)
	_, _ = dir.Lookup(context.Background(), failing, time.Second)
	if calls.Load() != 2 {
		t.Fatalf("a failure was retried at once: %d", calls.Load())
	}
	now = now.Add(11 * time.Minute)
	if _, err := dir.Lookup(context.Background(), failing, time.Second); !errors.Is(err, ibkrlib.ErrContractNoDefinition) || calls.Load() != 3 {
		t.Fatalf("retry after ten minutes: %v calls %d", err, calls.Load())
	}
	// A transient failure (no gateway) is retried after thirty seconds.
	if bondLinesTTL(ibkrlib.ErrIBKRUnavailable) != detailsTransientRetry || bondLinesTTL(context.DeadlineExceeded) != detailsTransientRetry {
		t.Fatal("a transient failure is cached like a missing line")
	}
	slow := ibkrlib.BondContractRequest{IDType: "CUSIP", ID: synthCUSIP60, Currency: "USD"}
	if _, err := dir.Lookup(context.Background(), slow, 10*time.Millisecond); !errors.Is(err, ErrLookupPending) {
		t.Fatalf("slow lookup = %v", err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		if lines, err := dir.Lookup(context.Background(), slow, 10*time.Millisecond); err == nil && len(lines) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the detached lookup never landed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d", calls.Load())
	}
}
