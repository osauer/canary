// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package spx

import (
	"context"
	"errors"
	"time"
)

// ErrNoDefinition is returned by a BarFetcher when the broker has no
// contract definition for the symbol. The engine leaves such a name out of
// the fetch plan until the next completed session: the answer does not
// change within one, and asking again on every retry pass only repeats it.
var ErrNoDefinition = errors.New("no security definition (skipped until the next session)")

// ErrGatewayStalled is returned by a BarFetcher that refused a fetch before
// the wire because the Gateway has stopped answering history on its session.
// The engine books it as a transport failure, not a coverage verdict.
var ErrGatewayStalled = errors.New("the Gateway is not answering historical data requests")

// Bar is a dated daily close and optional reported share volume. ObservedAt
// records acquisition here, never a historical publication time.
type Bar struct {
	Date       string    `json:"date"`
	Close      float64   `json:"close"`
	Volume     *int64    `json:"volume,omitempty"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
}

// BarFetcher is the daily-bar source the engine pulls from. The
// production implementation in internal/daemon/breadth_fetcher.go
// wraps *ibkr.Connector.FetchHistoricalDailyBars; unit tests use
// FakeBarFetcher below.
//
// Contract:
//   - FetchDaily returns bars in chronological order, oldest first.
//   - lookbackDays is a calendar-day duration, not a bar count.
//     Weekends, holidays and listing dates reduce the returned bars.
//   - Errors per-symbol are non-fatal to the engine: a refresh that
//     loses some names still returns a partial result rather than
//     failing the whole call.
//   - Cancellation honours the supplied context. A long-running
//     fetch must bail when ctx.Done() fires.
type BarFetcher interface {
	FetchDaily(ctx context.Context, symbol string, lookbackDays int) ([]Bar, error)
}
