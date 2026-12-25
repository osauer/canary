// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package closeseries

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Version is the version a series is stored at.
const Version = 1

// Keep bounds the closes a series holds; mandate.Closes are needed after
// alignment across calendars.
const Keep = 320

// Series is one persisted series.
type Series struct {
	Version  int                `json:"version"`
	Key      string             `json:"key"`
	Contract rpc.ContractParams `json:"contract"`
	Dates    []string           `json:"dates"`
	Closes   []float64          `json:"closes"`
	// FetchedAt is the source time of the last successful broker read and
	// Source the broker's basis label.
	FetchedAt time.Time `json:"fetched_at"`
	Source    string    `json:"source,omitempty"`
	// Market is the calendar the series is judged fresh on, when the need
	// named one (the core's listing exchange); empty is the US calendar.
	Market marketcal.Market `json:"market,omitempty"`
}

// QuotedIn reports whether a kept rate series is quoted in ccy: its
// closes are units of ccy per unit of the pair's other currency. A series
// kept without its contract is one from before the pair order was fixed,
// when every pair was asked for quoted in the converted currency.
func QuotedIn(series *Series, ccy string) bool {
	return wording.Code(series.Contract.Symbol) != wording.Code(ccy)
}

// Completed is series without the bars of sessions still open at its read. It
// also sanitizes documents retained by older builds: a bar dated after the last session settled at fetch time is not a close.
// Keep the original persisted observation until the normal refresh replaces it.
func Completed(series *Series) *Series {
	last, _, covered := settledSessions(series.FetchedAt, MarketOf(series))
	if !covered {
		return nil
	}
	n := len(series.Dates)
	for n > 0 && series.Dates[n-1] > last {
		n--
	}
	if n == 0 {
		return nil
	}
	if n == len(series.Dates) {
		return series
	}
	out := *series
	out.Dates, out.Closes = slices.Clone(series.Dates[:n]), slices.Clone(series.Closes[:n])
	return &out
}

func validSeries(s Series) error {
	if len(s.Dates) == 0 || len(s.Dates) != len(s.Closes) || len(s.Dates) > Keep || s.FetchedAt.IsZero() {
		return errors.New("series shape or clock invalid")
	}
	for i := range s.Dates {
		if _, err := time.Parse(time.DateOnly, s.Dates[i]); err != nil || !charthistory.IsFinitePrice(s.Closes[i]) || i > 0 && s.Dates[i] <= s.Dates[i-1] {
			return errors.New("series dates or closes invalid")
		}
	}
	return nil
}

// Input converts a persisted series to the evaluator's: an FX
// series reads as base units per unit of the other currency. A pair quoted
// in that currency (EUR.USD for a EUR book's dollars) is inverted; one
// quoted in base (EUR.USD for a USD book's euros) already reads that way.
func Input(series *Series, now time.Time) mandate.Series {
	out := mandate.Series{Key: series.Key, Dates: slices.Clone(series.Dates), Closes: slices.Clone(series.Closes), AsOf: series.FetchedAt, Stale: Stale(series, now)}
	if ccy, ok := strings.CutPrefix(LogicalKey(series.Key), "fx:"); ok && QuotedIn(series, ccy) {
		for i, c := range out.Closes {
			out.Closes[i] = 1 / c
		}
	}
	return out
}

// FromHistory is the broker's answer as the series need keeps: the newest Keep
// closes of completed sessions. It refuses an answer for another contract,
// another interval, or dates out of order.
func FromHistory(res *rpc.MarketHistoryResult, need Need, now time.Time) (*Series, error) {
	if res == nil || len(res.Points) == 0 {
		return nil, errors.New("no daily bars")
	}
	if !ContractMatches(res.Contract, need.Contract) {
		return nil, errors.New("daily history belongs to a different or unproven contract")
	}
	if res.Interval != "1 day" {
		return nil, fmt.Errorf("broker answered with %s bars, not daily", res.Interval)
	}
	series := &Series{Version: Version, Key: need.Key, Contract: res.Contract, FetchedAt: res.AsOf, Source: res.Source, Market: need.Market}
	for _, p := range res.Points {
		if !charthistory.IsFinitePrice(p.Value) || math.IsNaN(p.Value) {
			return nil, fmt.Errorf("invalid close on %s", p.At.UTC().Format(time.DateOnly))
		}
		day := p.At.UTC().Format(time.DateOnly)
		if n := len(series.Dates); n > 0 && day <= series.Dates[n-1] {
			return nil, errors.New("unordered daily bars")
		}
		series.Dates = append(series.Dates, day)
		series.Closes = append(series.Closes, p.Value)
	}
	if len(series.Dates) > Keep {
		series.Dates = series.Dates[len(series.Dates)-Keep:]
		series.Closes = series.Closes[len(series.Closes)-Keep:]
	}
	if err := validSeries(*series); err != nil {
		return nil, err
	}
	if series.FetchedAt.After(now) {
		series.FetchedAt = now
	}
	series = Completed(series)
	if series == nil {
		return nil, errors.New("no completed daily bars")
	}
	return series, nil
}
