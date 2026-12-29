// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// venue is a synthetic exchange serving one series: a read answers the bars
// it has printed by then that lie inside the window or tail asked for.
type venue struct {
	h     *Reader
	key   string
	p     rpc.MarketHistoryParams
	clock time.Time
	bars  []rpc.MarketHistoryPoint
	reads int
}

// openVenue is a followed series read once in full at start.
func openVenue(t *testing.T, contract rpc.ContractParams, rng string, start time.Time, bars ...time.Time) *venue {
	t.Helper()
	h, _, _, _, _ := historyFixture(t)
	v := &venue{clock: start}
	v.connect(h)
	for _, at := range bars {
		v.print(at)
	}
	var err error
	if v.key, v.p, err = h.Identity(rpc.MarketHistoryParams{Contract: contract, Range: rng}); err != nil {
		t.Fatal(err)
	}
	h.Follow(v.p)
	v.refresh(t)
	if v.reads != 1 || v.revision(t) != 1 {
		t.Fatalf("the first read must be stored: %d reads, revision %d", v.reads, v.revision(t))
	}
	return v
}

func (v *venue) connect(h *Reader) {
	v.h = h
	h.Clock = func() time.Time { return v.clock }
	h.Fetch = func(_ context.Context, p rpc.MarketHistoryParams, tail int, now time.Time) (*rpc.MarketHistoryResult, error) {
		v.reads++
		_, interval, _ := Window(p.Range, now)
		r := &rpc.MarketHistoryResult{Contract: p.Contract, Range: p.Range, Interval: interval, PriceBasis: "TRADES", RegularHoursOnly: interval == "1 day", TimestampKind: "instant", RequestedStart: requestStart(p, now), AsOf: now, CoverageStatus: "available"}
		if interval == "1 day" {
			r.TimestampKind = "session_date"
		}
		if from := now.AddDate(0, 0, -tail); tail > 0 && from.After(r.RequestedStart) {
			r.RequestedStart = from
		} else if tail < 0 {
			y, m, d := now.AddDate(0, 0, tail).Date()
			r.RequestedStart = time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		}
		for _, bar := range v.bars {
			if !bar.At.Before(r.RequestedStart) && !bar.At.After(now) {
				r.Points = append(r.Points, bar)
			}
		}
		r.Start, r.End = r.Points[0].At, r.Points[len(r.Points)-1].At
		return r, nil
	}
}

func (v *venue) print(at time.Time) {
	v.bars = append(v.bars, rpc.MarketHistoryPoint{At: at, Value: 100 + float64(len(v.bars)), Volume: new(int64(10))})
}

// restart is a new daemon on the same store.
func (v *venue) restart() {
	h := testReader(nil, "")
	h.Store = v.h.Store
	v.connect(h)
	h.Follow(v.p)
}

// refresh is one tick of the refresh worker.
func (v *venue) refresh(t *testing.T) {
	t.Helper()
	v.h.RefreshDue(t.Context())
}

// revision counts the saves of the series.
func (v *venue) revision(t *testing.T) int64 {
	t.Helper()
	doc, ok, err := v.h.Store.LoadChartCache(t.Context(), v.key)
	if err != nil || !ok {
		t.Fatalf("no stored series: %v", err)
	}
	return doc.Revision
}

// served is what a reader gets, which must cost no broker read.
func (v *venue) served(t *testing.T) *rpc.MarketHistoryResult {
	t.Helper()
	before := v.reads
	got, err := v.h.Serve(t.Context(), v.p)
	if err != nil || v.reads != before {
		t.Fatalf("serving the recorded series: %d broker reads, %v", v.reads-before, err)
	}
	return got
}

var (
	// quietStock trades on a venue without an embedded calendar, so it is
	// read every hour, also while the venue is closed.
	quietStock = rpc.ContractParams{ConID: 222333, Symbol: "SYNQ", SecType: "STK", Exchange: "SYNX", Currency: "EUR"}
	evening    = time.Date(2026, 9, 15, 20, 0, 0, 0, time.UTC)
	sessions   = []time.Time{time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)}
)

// A read that brings nothing new is remembered, not stored: readers see when
// the broker last answered and the worker keeps its cadence, while the store
// is left alone. The next new bar is stored at once.
func TestAReadWithoutNewsIsNotStored(t *testing.T) {
	v := openVenue(t, quietStock, "1M", evening, sessions...)
	for hour := 1; hour <= 8; hour++ {
		v.clock = evening.Add(time.Duration(hour) * time.Hour)
		v.refresh(t)
		if v.reads != 1+hour {
			t.Fatalf("hour %d: %d broker reads, want one an hour", hour, v.reads)
		}
		v.clock = v.clock.Add(time.Minute)
		v.refresh(t)
		if v.reads != 1+hour {
			t.Fatalf("hour %d: the series was read again a minute after an answer", hour)
		}
		got := v.served(t)
		if readAt := v.clock.Add(-time.Minute); !got.AsOf.Equal(readAt) || !got.Cache.FetchedAt.Equal(readAt) || got.Cache.RefreshDue {
			t.Fatalf("hour %d: served as of %s, fetched %s, refresh due %t; want the read at %s", hour, got.AsOf, got.Cache.FetchedAt, got.Cache.RefreshDue, readAt)
		}
		if retained, err := v.h.Retained(t.Context(), v.p); err != nil || !retained.AsOf.Equal(got.AsOf) {
			t.Fatalf("hour %d: the retained series is as of %v, want %s: %v", hour, retained, got.AsOf, err)
		}
	}
	doc, _, err := v.h.Store.LoadChartCache(t.Context(), v.key)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Revision != 1 {
		t.Fatalf("eight reads without a new bar were stored %d times", doc.Revision-1)
	}
	if got := v.served(t); !got.Cache.StoredAt.Equal(doc.UpdatedAt) {
		t.Fatalf("served as stored at %s, stored at %s", got.Cache.StoredAt, doc.UpdatedAt)
	}

	v.print(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
	v.clock = evening.Add(12 * time.Hour)
	v.refresh(t)
	if got := v.served(t); v.revision(t) != 2 || !got.End.Equal(v.bars[2].At) || !got.AsOf.Equal(v.clock) {
		t.Fatalf("a new bar must be stored and served: revision %d, end %s, as of %s", v.revision(t), got.End, got.AsOf)
	}
}

// The stored copy's read time never falls more than a day behind, so a series
// read all the time does not look abandoned to the store or to a restart.
func TestAReadWithoutNewsIsStoredOnceADay(t *testing.T) {
	v := openVenue(t, quietStock, "1M", evening, sessions...)
	for hour := 1; hour <= 50; hour++ {
		v.clock = evening.Add(time.Duration(hour) * time.Hour)
		v.h.Follow(v.p)
		v.refresh(t)
		want := int64(1 + hour/24)
		if got := v.revision(t); got != want {
			t.Fatalf("after %d hourly reads without a new bar: revision %d, want %d", hour, got, want)
		}
	}
}

// A restart forgets the reads that stored nothing: it serves the stored bars
// and asks the broker once.
func TestARestartReadsAQuietSeriesOnce(t *testing.T) {
	v := openVenue(t, quietStock, "1M", evening, sessions...)
	v.clock = evening.Add(time.Hour)
	v.refresh(t)
	v.clock = v.clock.Add(30 * time.Minute)
	v.restart()
	if got := v.served(t); !got.AsOf.Equal(evening) || len(got.Points) != len(sessions) {
		t.Fatalf("after a restart: as of %s with %d bars, want the stored document", got.AsOf, len(got.Points))
	}
	before := v.reads
	for range 3 {
		v.refresh(t)
		v.clock = v.clock.Add(time.Minute)
	}
	if v.reads != before+1 || v.revision(t) != 1 {
		t.Fatalf("after a restart: %d broker reads, revision %d; want one read and no save", v.reads-before, v.revision(t))
	}
}

// The store evicts the series saved longest ago. One that is read all the
// time without news outlives those nobody reads.
func TestAQuietSeriesOutlivesTheStoresEviction(t *testing.T) {
	v := openVenue(t, quietStock, "1M", evening, sessions...)
	save := func(i int) string {
		sum := sha256.Sum256([]byte(strconv.Itoa(i)))
		key := hex.EncodeToString(sum[:])
		if _, err := v.h.Store.SaveChartCache(t.Context(), key, []byte(`{"other":true}`)); err != nil {
			t.Fatal(err)
		}
		return key
	}
	var others []string
	for i := range 749 {
		others = append(others, save(i))
	}
	v.clock = evening.Add(25 * time.Hour)
	v.h.Follow(v.p)
	v.refresh(t)
	save(749)
	if _, ok, err := v.h.Store.LoadChartCache(t.Context(), v.key); err != nil || !ok {
		t.Fatalf("the series read an hour ago was evicted: %v", err)
	}
	if _, ok, err := v.h.Store.LoadChartCache(t.Context(), others[0]); err != nil || ok {
		t.Fatalf("the store must have evicted the series saved longest ago: kept=%t %v", ok, err)
	}
}

// Every other change is stored although the bars are the same: a full read
// moves the reconciliation clock.
func TestAFullReadIsStoredWithoutNewBars(t *testing.T) {
	v := openVenue(t, quietStock, "1M", evening, sessions...)
	saved, _, err := v.h.load(t.Context(), v.key)
	if err != nil {
		t.Fatal(err)
	}
	reconcile := saved.FullReadAt.Add(reconcileEvery)
	v.clock = reconcile.Add(-time.Hour)
	v.h.Follow(v.p)
	v.refresh(t)
	before := v.revision(t)
	v.clock = reconcile
	v.refresh(t)
	saved, _, err = v.h.load(t.Context(), v.key)
	if err != nil || v.revision(t) != before+1 || !saved.FullReadAt.Equal(reconcile) {
		t.Fatalf("the weekly full read must be stored: revision %d after %d, full read at %s: %v", v.revision(t), before, saved.FullReadAt, err)
	}
}
