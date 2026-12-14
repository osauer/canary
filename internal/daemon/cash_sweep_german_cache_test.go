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
	down := errors.New("german bill factsheet is unreachable")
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
}
