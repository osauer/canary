// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
)

// listedOnlyReads is a broker that supplies listed shares and funds and
// refuses every other kind, as OpenD does.
type listedOnlyReads struct{ broker.Reads }

func (listedOnlyReads) BriefQuote(_ context.Context, in broker.Instrument, _ []string, _ time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
	if in.SecType != "STK" {
		return broker.BriefQuote{}, broker.ErrNotSupplied
	}
	q := broker.BriefQuote{Last: 79.4, FeedType: 1, ObservedAt: time.Now()}
	done(q)
	return q, nil
}

func (listedOnlyReads) DailyBars(_ context.Context, in broker.Instrument, _ int) ([]broker.Bar, error) {
	if in.SecType != "STK" {
		return nil, broker.ErrNotSupplied
	}
	return []broker.Bar{{Time: time.Now(), Close: 79.4}}, nil
}

// Every regime input goes out under its own kind, so a broker without indices
// or currency pairs refuses it instead of reading another security under the
// same letters, and the refused inputs are named.
func TestRegimeReaderNamesWhatABrokerDoesNotSupply(t *testing.T) {
	deps := productionRegimeDeps(listedOnlyReads{}, regimeSources{}, t.Logf, nil, nil, time.Now)
	ctx := t.Context()
	for _, sym := range []string{"HYG", "SPY"} {
		if q := deps.snapshot(ctx, sym, 5*time.Second); q.Price <= 0 || q.Refusal != nil {
			t.Errorf("%s snapshot: %+v", sym, q)
		}
		if bars, err := deps.history(ctx, sym, 60); err != nil || len(bars) == 0 {
			t.Errorf("%s daily bars: %d bars, %v", sym, len(bars), err)
		}
	}
	for _, sym := range []string{"VIX", "VIX3M", "USD.JPY"} {
		if q := deps.snapshot(ctx, sym, 5*time.Second); !errors.Is(q.Refusal, broker.ErrNotSupplied) || q.Price != 0 {
			t.Errorf("%s snapshot is not refused as not supplied: %+v", sym, q)
		}
		if _, err := deps.history(ctx, sym, 60); !errors.Is(err, broker.ErrNotSupplied) {
			t.Errorf("%s daily bars: %v, want not supplied", sym, err)
		}
	}
	if q := deps.snapshotWith52WHigh(ctx, "SPY", 5*time.Second); q.Price <= 0 {
		t.Errorf("SPY with 52-week high: %+v", q)
	}
	if got := deps.gaps.List(); !slices.Equal(got, []string{"USD.JPY", "VIX", "VIX3M"}) {
		t.Errorf("refused inputs %v", got)
	}
}
