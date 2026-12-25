// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/setups"
)

func TestSetupCalendarSelectsTwentyPriorComparableSessions(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-09-30T10:15:00-04:00")
	current, prior, err := SessionWindows(at, 20)
	if err != nil || len(prior) != 20 {
		t.Fatal(err, len(prior))
	}
	for i, p := range prior {
		if !p.Close.Before(current.Open) || p.Close.Sub(p.Open) != current.Close.Sub(current.Open) || p.Open.Weekday() == time.Saturday || p.Open.Weekday() == time.Sunday {
			t.Fatal("noncomparable session", p)
		}
		if i > 0 && !p.Open.After(prior[i-1].Open) {
			t.Fatal("unordered baseline")
		}
	}
	// Thanksgiving's early close cannot borrow regular-session baselines.
	early, _ := time.Parse(time.RFC3339, "2026-11-27T10:15:00-05:00")
	if _, _, err := SessionWindows(early, 20); err == nil {
		t.Fatal("invented twenty early-close sessions")
	}
}

func TestSetupHistoryAcquisitionIsBoundedAndNoFutureBarsLeak(t *testing.T) {
	start := time.Date(2026, 9, 1, 13, 30, 0, 0, time.UTC)
	end := start.Add(3*ReadSpan - 24*time.Hour)
	count := 0
	bars, err := collectHistory(t.Context(), start, end, func(_ context.Context, from, to time.Time) ([]broker.Bar, error) {
		count++
		if to.Sub(from) > ReadSpan || to.After(end) {
			t.Fatal("unbounded read")
		}
		return []broker.Bar{{Time: from}, {Time: to}, {Time: from.Add(-time.Minute)}}, nil
	})
	if err != nil || count != 3 || len(bars) != 3 {
		t.Fatal(err, count, len(bars))
	}
	for _, b := range bars {
		if b.Time.Before(start) || !b.Time.Before(end) {
			t.Fatal("outside history window")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = collectHistory(ctx, start, end, func(context.Context, time.Time, time.Time) ([]broker.Bar, error) {
		t.Fatal("read after cancellation")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSetupBarsCarryIBKRTradeCounts(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-09-30T09:30:00-04:00")
	session := setups.Session{Date: "2026-09-30", Open: at, Close: at.Add(390 * time.Minute)}
	bar := func(minute, volume int64, count int) broker.Bar {
		return broker.Bar{Time: at.Add(time.Duration(minute) * time.Minute), Open: 10, High: 10, Low: 10, Close: 10, Volume: volume, BarCount: count}
	}
	got := AttachBars([]setups.Session{session}, []broker.Bar{bar(0, 500, 37), bar(5, 0, 0), bar(10, 500, 0), bar(15, 500, -1)})[0].Bars
	if len(got) != 4 || got[0].Trades == nil || *got[0].Trades != 37 {
		t.Fatalf("reported count lost: %+v", got)
	}
	if got[1].Trades == nil || *got[1].Trades != 0 {
		t.Fatal("a bar without volume or trades is a known zero")
	}
	if got[2].Trades != nil || got[3].Trades != nil {
		t.Fatal("a missing count must stay unknown, never zero trades with volume")
	}
}
