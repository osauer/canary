// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The issuer's factsheet is read once a day per bill, not on every rebuild;
// while the issuer's site fails, one read is tried per retry interval for
// all bills together, a receipt already held serves until it is two days
// old, and a bill never read reports the failure.
func TestGermanBillFactsheetIsReadOnceADayAndOutagesAreNotRetriedPerBill(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	isins := []string{"DE000BU0E352", "DE000BU0E378", "DE000BU0E360", "DE000BU0E386", "DE000BU0E394"}
	fetched := 0
	down := errGermanBillUnreachable
	var failing bool
	cache := &germanBillCache{now: func() time.Time { return now }, fetch: func(_ context.Context, isin string) (germanBill, error) {
		fetched++
		if failing {
			return germanBill{}, down
		}
		return germanBill{ISIN: isin, FetchedAt: now}, nil
	}}
	rebuild := func(name string, list []string, wantFetched int, wantErr bool) []germanBill {
		t.Helper()
		var out []germanBill
		for _, isin := range list {
			bill, err := cache.read(context.Background(), isin)
			if (err != nil) != wantErr || (err == nil && bill.ISIN != isin) {
				t.Fatalf("%s: %s = %+v, %v; want error %v", name, isin, bill, err, wantErr)
			}
			out = append(out, bill)
		}
		if fetched != wantFetched {
			t.Fatalf("%s: the factsheet was requested %d times in all, want %d", name, fetched, wantFetched)
		}
		return out
	}
	first := now
	rebuild("first rebuild", isins[:4], 4, false)
	for range 3 {
		now = now.Add(30 * time.Second)
		rebuild("a rebuild the same day", isins[:4], 4, false)
	}
	now = first.Add(24 * time.Hour)
	rebuild("a day on", isins[:4], 8, false)

	// The site goes down a day later: one request for all bills, receipts
	// held keep serving with the time they were read, a new bill fails.
	failing = true
	now = first.Add(48*time.Hour + time.Minute)
	if got := rebuild("outage", isins[:4], 9, false); !got[0].FetchedAt.Equal(first.Add(24 * time.Hour)) {
		t.Fatalf("during the outage the receipt reads %v, want the time it was fetched", got[0].FetchedAt)
	}
	rebuild("outage, a bill never read", isins[4:], 9, true)
	now = now.Add(30 * time.Second)
	rebuild("outage, next rebuild", isins[:4], 9, false)
	now = now.Add(15 * time.Minute)
	rebuild("outage, after the retry interval", isins[:4], 10, false)

	// Two days after the last receipt nothing is served.
	now = first.Add(72*time.Hour + time.Minute)
	rebuild("receipts past two days", isins[:1], 11, true)
	rebuild("receipts past two days, same rebuild", isins[1:4], 11, true)

	// The site returns: the next try reads again.
	failing = false
	now = now.Add(15 * time.Minute)
	rebuild("recovered", isins, 16, false)

	// A factsheet the site answers and Canary refuses holds only its own
	// bill, whichever order the bills are listed in.
	refused := errors.New("german bill factsheet is not the expected bill")
	bad := "DE000BU0E402"
	fetched = 0
	perBill := &germanBillCache{now: func() time.Time { return now }, fetch: func(_ context.Context, isin string) (germanBill, error) {
		fetched++
		if isin == bad {
			return germanBill{}, refused
		}
		return germanBill{ISIN: isin, FetchedAt: now}, nil
	}}
	for round, want := range []int{3, 3, 4} {
		if _, err := perBill.read(context.Background(), bad); !errors.Is(err, refused) {
			t.Fatalf("round %d: the refused bill = %v", round, err)
		}
		for _, isin := range isins[:2] {
			if bill, err := perBill.read(context.Background(), isin); err != nil || bill.ISIN != isin {
				t.Fatalf("round %d: %s behind a refused bill = %+v, %v", round, isin, bill, err)
			}
		}
		if fetched != want {
			t.Fatalf("round %d: %d requests, want %d", round, fetched, want)
		}
		now = now.Add(8 * time.Minute)
	}

	// A read its caller cut short is not remembered as a failure.
	fetched = 0
	cut := &germanBillCache{now: func() time.Time { return now }, fetch: func(context.Context, string) (germanBill, error) {
		fetched++
		return germanBill{}, errGermanBillUnreachable
	}}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for range 2 {
		if _, err := cut.read(ended, isins[0]); err == nil {
			t.Fatal("a cut read returned a bill")
		}
	}
	if fetched != 2 {
		t.Fatalf("after a read its caller cut short the next read made %d requests in all, want 2", fetched)
	}
}
