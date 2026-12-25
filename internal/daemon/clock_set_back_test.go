// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/ruledata"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// marketEventsWithAShortStock is a market-event cache over a book with one short
// stock, SYNB. Its sources answer unless they are down.
func marketEventsWithAShortStock(clock func() time.Time, down bool) *marketevents.Cache {
	outage := errors.New("synthetic outage")
	return marketevents.New(marketevents.Options{
		Now: clock, NoIBKRHosts: true, // the short-stock file is off, so TWS is asked for the fee
		StreamHealth: classifyPortfolioStreamHealth, PositionsInScope: cachedPositionsMatchBrokerScope,
		Sources: marketevents.Sources{
			RegSHO: func(context.Context, time.Time) (marketevents.RegSHOEntry, error) {
				if down {
					return marketevents.RegSHOEntry{}, outage
				}
				return marketevents.RegSHOEntry{AsOf: clock(), SourceURL: "synthetic", Symbols: map[string]marketevents.RegSHORecord{"SYNB": {Symbol: "SYNB"}}}, nil
			},
			Halts: func(context.Context) (marketevents.HaltsEntry, error) {
				if down {
					return marketevents.HaltsEntry{}, outage
				}
				halts := marketevents.HaltsEntry{AsOf: clock(), SourceURL: "synthetic"}
				err := json.Unmarshal(fmt.Appendf(nil, `[{"symbol":"SYNB","reason_code":"T1","halted_at":%q}]`, clock().Format(time.RFC3339)), &halts.Records)
				return halts, err
			},
			HistoricalFeeRates: func(context.Context, ibkr.Contract, int, time.Duration) ([]ibkr.HistoricalBar, error) {
				if down {
					return nil, outage
				}
				session, _, _ := marketcal.LastCompletedSession(clock(), marketcal.MarketUSEquity)
				return []ibkr.HistoricalBar{{Date: strings.ReplaceAll(session.Date, "-", ""), Close: 0.25}}, nil
			},
			Positions: func() ([]*ibkr.RawPosition, ibkr.PortfolioStreamHealth, error) {
				return syntheticPortfolioStream([]*ibkr.RawPosition{{Account: "DU123", Position: -50, Contract: ibkr.Contract{
					ConID: 910011, Symbol: "SYNB", SecType: "STK", Currency: "USD", Exchange: "SMART",
				}}}, clock())()
			},
			Inventory: func() (marketevents.InventoryTransport, bool) { return marketevents.InventoryTransport{}, false },
		},
	})
}

// readShortStock returns SYNB's borrow fee and the status of the two lists.
func readShortStock(t *testing.T, c *marketevents.Cache) (fee *float64, regSHO, halts string) {
	t.Helper()
	res := c.Snapshot(t.Context(), []string{"SYNB"}, nil, nil, func() stateio.BrokerScope { return borrowHealthScope })
	for _, row := range res.BorrowFeeCoverage {
		fee = row.FeeRate
	}
	for _, health := range res.SourceHealth {
		switch health.Source {
		case "reg_sho_threshold":
			regSHO = health.Status
		case "trading_halts":
			halts = health.Status
		}
	}
	return fee, regSHO, halts
}

// The clock is set back two minutes and the daemon restarts: every market
// document written in those two minutes is dated in the future. The daemon
// opens its store, says so once without naming a holding, and serves none of
// it.
func TestDaemonOpensItsStoreAfterTheClockIsSetBack(t *testing.T) {
	dir := shortTempDir(t)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"announcement":"Earnings announcement* for SYNTH: Feb 2, 2099"},"message":null,"status":{"rCode":200}}`)
	}))
	defer source.Close()

	open := func(log *bytes.Buffer, events *marketevents.Cache) *Server {
		t.Helper()
		srv := New(Options{
			Config:     &config.Resolved{Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99)}},
			SocketPath: filepath.Join(dir, "ibkrd.sock"), Version: "test",
			Logger: NewLogger(log, "info"), StateDatabasePath: filepath.Join(dir, "daemon.db"), DisableMacroSources: true,
		})
		srv.marketCaches.marketEvents = events
		if err := srv.openCoreStore(t.Context()); err != nil {
			t.Fatalf("open the store: %v", err)
		}
		return srv
	}

	var before bytes.Buffer
	srv := open(&before, marketEventsWithAShortStock(time.Now, true))
	later := time.Now().UTC().Add(2 * time.Minute)
	clock := func() time.Time { return later }
	rates := fxrates.New(clock)
	if err := rates.UseCoreStore(srv.coreStore); err != nil {
		t.Fatal(err)
	}
	rates.Put("EUR", "USD", 0.86)
	seed := marketEventsWithAShortStock(clock, false)
	if err := seed.UseCoreStore(srv.coreStore); err != nil {
		t.Fatal(err)
	}
	if fee, regSHO, halts := readShortStock(t, seed); fee == nil || regSHO != rpc.SourceStatusOK || halts != rpc.SourceStatusOK {
		t.Fatalf("the fixture stored fee %v, lists %s and %s", fee, regSHO, halts)
	}
	srv.earningsState.earnings.SetClockForTest(clock)
	srv.earningsState.earnings.SetFetchURLForTest(source.URL + "/%s")
	srv.earningsState.earnings.RefreshTarget(t.Context(), earnings.RefreshTarget{Symbol: "SYNTH"})
	if state, ok := srv.earningsState.earnings.SymbolStateForTest("SYNTH"); !ok || state.Resolution.Status != rpc.EarningsStatusDate {
		t.Fatalf("the fixture stored no earnings date: %+v", state.Resolution)
	}
	if err := srv.closeCoreStore(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(before.String(), "future") {
		t.Fatalf("a store with nothing from the future was reported:\n%s", before.String())
	}

	var log bytes.Buffer
	restarted := open(&log, marketEventsWithAShortStock(time.Now, true))
	defer func() { _ = restarted.closeCoreStore() }()
	if _, _, ok := restarted.marketCaches.fxRates.Get("EUR", "USD", fxrates.TTL); ok {
		t.Fatal("a currency rate from the future was served")
	}
	if fee, regSHO, halts := readShortStock(t, restarted.marketCaches.marketEvents); fee != nil || regSHO != rpc.SourceStatusUnknown || halts != rpc.SourceStatusUnknown {
		t.Fatalf("market events from the future were served: fee %v, lists %s and %s", fee, regSHO, halts)
	}
	// The second provider's refusal stays, so that it is not asked too soon.
	if view, _ := restarted.earningsState.earnings.Resolution("SYNTH"); view.Entry.Date != "" {
		t.Fatalf("an earnings date from the future was served: %+v", view)
	}
	if strings.Count(log.String(), "dated in the future") != 1 ||
		!strings.Contains(log.String(), "currency rates 1, borrow fees 1, exchange lists 2, earnings dates 1") {
		t.Fatalf("want one line with the counts, got:\n%s", log.String())
	}
	for _, name := range []string{"USD", "SYNB", "SYNTH"} {
		if strings.Contains(log.String(), name) {
			t.Fatalf("the log names %s:\n%s", name, log.String())
		}
	}
}

// Two earnings providers, one of which answered in the minutes the clock was
// set back by. Without that answer the other's "no date" is no verdict: the
// name reads unknown, and the source counts as not answered, until the lost
// provider is asked again.
func TestLostEarningsAnswerLeavesNoVerdict(t *testing.T) {
	t.Parallel()
	restart := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	for name, nasdaqAhead := range map[string]bool{"Nasdaq ahead": true, "WSH ahead": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := restart.Add(-time.Hour)
			ahead := func() bool { return now.After(restart) }
			nasdaq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if nasdaqAhead && !ahead() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				date := ""
				if ahead() {
					date = "Feb 2, 2027"
				}
				fmt.Fprintf(w, `{"data":{"announcement":"Earnings announcement* for SYNTH: %s"},"message":null,"status":{"rCode":200}}`, date)
			}))
			defer nasdaq.Close()
			store := openMarketTestCoreStore(t)
			open := func() *earnings.Cache {
				cache := earnings.NewCacheMemory(nil, nil)
				cache.SetClockForTest(func() time.Time { return now })
				cache.SetFetchURLForTest(nasdaq.URL + "/%s")
				if err := cache.SetSecondaryProvider(earnings.WSHProvider, func(context.Context, string) (earnings.ProviderFetchResult, error) {
					switch {
					case nasdaqAhead:
						return earnings.ProviderFetchResult{Status: rpc.EarningsStatusNoDatePublished}, nil
					case ahead():
						return earnings.ProviderFetchResult{Status: rpc.EarningsStatusDate, Entry: earnings.Entry{Date: "2027-02-02"}}, nil
					}
					return earnings.TransportFailureResult(rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true, now), errors.New("synthetic outage")
				}); err != nil {
					t.Fatal(err)
				}
				if err := cache.UseCoreStore(store); err != nil {
					t.Fatal(err)
				}
				return cache
			}
			judge := func(cache *earnings.Cache) (rpc.EarningsInfo, rpc.SourceHealth, bool) {
				s := &Server{earningsState: earningsRuntime{earnings: cache}}
				_, infos := s.assembleEarnings(t.Context(), []risk.NameInput{{Symbol: "SYNTH"}}, risk.DefaultRulebookPolicy(),
					marketcal.NewWithClock(func() time.Time { return now }), now, false)
				health, degraded := ruledata.EarningsHealth(infos, now)
				return infos[0], health, degraded
			}

			target := earnings.RefreshTarget{Symbol: "SYNTH"}
			cache := open()
			cache.RefreshTarget(t.Context(), target)
			now = restart.Add(2 * time.Minute)
			cache.RefreshTarget(t.Context(), target)
			if info, _, _ := judge(cache); info.Status != rpc.EarningsStatusDate {
				t.Fatalf("the fixture stored no date in the last two minutes: %+v", info)
			}

			now = restart
			restarted := open()
			info, health, degraded := judge(restarted)
			if info.Status == rpc.EarningsStatusNoDatePublished || info.Status == rpc.EarningsStatusDate || info.Date != "" {
				t.Fatalf("a name that lost an answer reads %q %q, want unknown", info.Status, info.Date)
			}
			if !degraded || health.Status != rpc.SourceStatusDegraded {
				t.Fatalf("the source counts as answered: %+v", health)
			}

			now = restart.Add(3 * time.Minute)
			restarted.RefreshTarget(t.Context(), target)
			if info, _, _ := judge(restarted); info.Status != rpc.EarningsStatusDate {
				t.Fatalf("the lost provider was not asked again: %+v", info)
			}
		})
	}
}
