// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

type delayedChartFake struct {
	delayedBars []ibkrlib.HistoricalBar
	delayedErr  error
	leaseErr    error
	calls       int
	leased      int
	released    int
	inLease     bool
}

func (f *delayedChartFake) FetchChartBars(context.Context, ibkrlib.Contract, int, string, time.Duration) (ibkrlib.ChartSeries, error) {
	f.calls++
	if !f.inLease {
		return ibkrlib.ChartSeries{}, errors.New("read outside the delayed lease")
	}
	return ibkrlib.ChartSeries{Bars: f.delayedBars}, f.delayedErr
}

func (f *delayedChartFake) BeginDelayedHistoricalData(context.Context) (func(), error) {
	if f.leaseErr != nil {
		return nil, f.leaseErr
	}
	f.leased++
	f.inLease = true
	return func() { f.released++; f.inLease = false }, nil
}

// A history read IBKR refuses for want of a market data permission is read
// again under a delayed lease, which is released whatever the answer; a
// refusal of the delayed read too, or no lease, returns the original refusal
// (the account has no Xetra subscription). Moved from the daemon with the
// retry in WP2; the assertions are the daemon's.
func TestHistoryRefusedForPermissionReadsDelayed(t *testing.T) {
	refused := &ibkrlib.HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:No market data permissions for IBIS2 STK"}
	if !ibkrlib.HistoricalNotEntitled(refused) {
		t.Fatal("the fixture refusal is not an entitlement refusal")
	}
	contract := ibkrlib.Contract{Symbol: "MFEH", SecType: "STK", Exchange: "IBIS2", Currency: "EUR"}
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, format) }

	f := &delayedChartFake{delayedBars: []ibkrlib.HistoricalBar{{Close: 101.5}, {Close: 102}}}
	series, err := fetchChartBarsDelayed(t.Context(), f, contract, 30, "1 day", time.Second, refused, logf)
	if err != nil || len(series.Bars) != 2 || f.leased != 1 || f.released != 1 || f.calls != 1 || len(logged) != 1 {
		t.Fatalf("delayed read: %+v %v, fake %+v, logged %d", series, err, f, len(logged))
	}

	f = &delayedChartFake{delayedErr: &ibkrlib.HistoricalRequestError{Code: 162, Message: "No market data permissions for IBIS2 STK"}}
	if _, err := fetchChartBarsDelayed(t.Context(), f, contract, 30, "1 day", time.Second, refused, logf); err != refused || f.released != 1 {
		t.Fatalf("delayed read refused too: %v, fake %+v, want the original refusal and the lease released", err, f)
	}

	f = &delayedChartFake{leaseErr: errors.New("IBKR connection not available")}
	if _, err := fetchChartBarsDelayed(t.Context(), f, contract, 30, "1 day", time.Second, refused, logf); err != refused || f.calls != 0 {
		t.Fatalf("no lease: %v, calls %d, want the original refusal and no read", err, f.calls)
	}

	other := errors.New("broker session changed")
	f = &delayedChartFake{delayedErr: other}
	if _, err := fetchChartBarsDelayed(t.Context(), f, contract, 30, "1 day", time.Second, refused, nil); !errors.Is(err, other) || f.released != 1 {
		t.Fatalf("another failure of the delayed read: %v, want it named", err)
	}
}

func simConnector(t *testing.T, sim *twssim.Server) *ibkrlib.Connector {
	t.Helper()
	base := ibkrlib.DefaultConfig()
	base.Host = "127.0.0.1"
	base.Port = sim.Port()
	base.ClientID = 41
	base.UseTLS = false
	base.EnableTLSFallback = false
	conn := ibkrlib.NewConnector(&ibkrlib.ConnectorConfig{BaseConfig: base})
	if err := conn.Start(t.Context()); err != nil {
		t.Fatalf("Start connector: %v", err)
	}
	t.Cleanup(func() { _ = conn.Stop() })
	return conn
}

func TestBriefQuoteAllowsNilDoneCallback(t *testing.T) {
	a := New(simConnector(t, twssim.Start(t, twssim.Options{})), 1, nil)
	got, err := a.BriefQuote(t.Context(), broker.Instrument{Symbol: "SYNB"}, nil, 2*time.Second, nil)
	if err != nil || (got.Bid <= 0 && got.Ask <= 0 && got.Last <= 0) {
		t.Fatalf("BriefQuote with nil done = %+v, %v; want populated quote without panic", got, err)
	}
}

// A look says when the feed may still be corrected, and names no mode until
// then: the caller decides whether to wait.
func TestBriefQuoteNamesNoModeWhileTheFeedMayBeCorrected(t *testing.T) {
	a := New(simConnector(t, twssim.Start(t, twssim.Options{})), 1, nil)
	var pending bool
	got, err := a.BriefQuote(t.Context(), broker.Instrument{Symbol: "SYNB"}, nil, 5*time.Second, func(q broker.BriefQuote) bool {
		if q.FeedPending {
			pending = true
			if q.FeedType != 0 {
				t.Errorf("mode %d named while it may be corrected", q.FeedType)
			}
		}
		return q.Last > 0 && !q.FeedPending
	})
	if err != nil || !pending || got.FeedType != 1 || got.FeedPending {
		t.Fatalf("look = %+v, %v, pending seen %v; want a live line after a pending one", got, err, pending)
	}
}
