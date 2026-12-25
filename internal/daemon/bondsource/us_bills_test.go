// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondsource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TreasuryDirect's list: bills with a CUSIP, issue and maturity date; a
// reopened CUSIP counts once; an announced record without a maturity and a
// note are skipped.
// Synthetic bill identifiers with valid check digits; none names a real
// security.
const (
	synthCUSIP35 = "912797ZZ3"
	synthCUSIP90 = "912797ZX8"
	synthDEBill  = "DE000BU0ZZ19"
	synthDEBill2 = "DE000BU0ZZ27"
)

func testNow() time.Time { return time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC) }

func TestParseTreasuryDirectBills(t *testing.T) {
	body := `[
{"cusip":"912797ZZ3","issueDate":"2026-09-03T00:00:00","maturityDate":"2026-11-05T00:00:00","securityType":"Bill","securityTerm":"8-Week"},
{"cusip":"912797ZZ3","issueDate":"2026-10-01T00:00:00","maturityDate":"2026-11-05T00:00:00","securityType":"Bill","securityTerm":"5-Week"},
{"cusip":"912797ZY6","issueDate":"2026-10-08T00:00:00","maturityDate":"","securityType":"Bill","securityTerm":"6-Week"},
{"cusip":"91282CZZ7","issueDate":"2026-09-30T00:00:00","maturityDate":"2028-09-30T00:00:00","securityType":"Note","securityTerm":"2-Year"},
{"cusip":"912797ZX9","issueDate":"2026-09-10T00:00:00","maturityDate":"2027-03-11T00:00:00","securityType":"Bill","securityTerm":"26-Week"},
{"cusip":"912797ZX8","issueDate":"2026-09-10T00:00:00","maturityDate":"2027-03-11T00:00:00","securityType":"Bill","securityTerm":"26-Week"}
]`
	bills, err := parseTreasuryDirectBills(strings.NewReader(body))
	if err != nil || len(bills) != 2 || bills[0].CUSIP != synthCUSIP35 || bills[0].IssueDate != "2026-09-03" || bills[0].MaturityDate != "2026-11-05" ||
		bills[1].CUSIP != synthCUSIP90 || bills[1].MaturityDate != "2027-03-11" {
		t.Fatalf("bills = %+v err %v", bills, err)
	}
	if _, err := parseTreasuryDirectBills(strings.NewReader(`[]`)); err == nil {
		t.Fatal("an empty list parsed")
	}
	if _, err := parseTreasuryDirectBills(strings.NewReader(`{"error":"x"}`)); err == nil {
		t.Fatal("an object parsed")
	}
}

// The list refreshes once a day, serves up to two days, retries a failure
// after 15 minutes, and a failure with nothing to serve reads unreachable.
func TestTreasuryBillUniverseAging(t *testing.T) {
	now := testNow()
	fetches := 0
	fail := errors.New("HTTP 503")
	var next error
	u := &USBills{fetch: func(context.Context) ([]USBill, error) {
		fetches++
		if next != nil {
			return nil, next
		}
		return []USBill{{CUSIP: synthCUSIP35, IssueDate: "2026-09-03", MaturityDate: "2026-11-05"}}, nil
	}}
	if _, _, reason := u.Snapshot(now); !strings.Contains(reason, "not been read") || !u.due(now) {
		t.Fatalf("cold universe = %q due %v", reason, u.due(now))
	}
	next = fail
	if err := u.refresh(context.Background(), now, nil); err == nil {
		t.Fatal("a failed read succeeded")
	}
	if _, _, reason := u.Snapshot(now); !strings.Contains(reason, "unreachable: HTTP 503") || u.due(now.Add(10*time.Minute)) || !u.due(now.Add(15*time.Minute)) {
		t.Fatalf("after failure = %q", reason)
	}
	next = nil
	var persisted treasuryBillUniverseRecord
	if err := u.refresh(context.Background(), now, func(_ context.Context, rec treasuryBillUniverseRecord) error { persisted = rec; return nil }); err != nil {
		t.Fatal(err)
	}
	if bills, at, reason := u.Snapshot(now.Add(47 * time.Hour)); reason != "" || len(bills) != 1 || !at.Equal(now) || len(persisted.Bills) != 1 {
		t.Fatalf("served = %v %v %q persisted %+v", bills, at, reason, persisted)
	}
	if u.due(now.Add(23*time.Hour)) || !u.due(now.Add(25*time.Hour)) {
		t.Fatal("refresh cadence is not daily")
	}
	if _, _, reason := u.Snapshot(now.Add(49 * time.Hour)); !strings.Contains(reason, "more than two days ago") {
		t.Fatalf("stale list = %q", reason)
	}
	if fetches != 2 {
		t.Fatalf("fetches = %d", fetches)
	}
}

// A stopped daemon waits for the loop: it must end while a read is blocked,
// without a warning, and read nothing more, though another read is asked for
// and the list is due. Which of the stop and the request the loop sees first
// is chance, so the stop is tried often.
func TestUSBillsStopWhileAReadIsBlocked(t *testing.T) {
	for range 50 {
		reading := make(chan struct{}, 1)
		fetches := 0
		u := LoadUSBills(nil)
		u.fetch = func(ctx context.Context) ([]USBill, error) {
			fetches++
			select {
			case reading <- struct{}{}:
			default:
			}
			<-ctx.Done()
			u.mu.Lock()
			u.lastAttempt = time.Time{}
			u.mu.Unlock()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			u.KeepFresh(ctx, nil, func() bool { return true }, func(format string, _ ...any) { t.Errorf("warned: %s", format) })
		}()
		<-reading
		u.RequestRefresh()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the loop outlived its context")
		}
		if !u.due(time.Now()) {
			t.Fatal("the list is not due, so the count below proves nothing")
		}
		if fetches != 1 {
			t.Fatalf("the list was read %d times, want once", fetches)
		}
	}
}

// A loop started after the stop reads nothing at all.
func TestUSBillsReadNothingOnceStopped(t *testing.T) {
	u := LoadUSBills(nil)
	u.fetch = func(context.Context) ([]USBill, error) {
		t.Error("the list was read after the stop")
		return nil, context.Canceled
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u.KeepFresh(ctx, nil, func() bool { return true }, t.Logf)
}
