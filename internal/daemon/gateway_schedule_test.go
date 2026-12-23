// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func scheduleTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, e := time.Parse(time.RFC3339, s)
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func TestGatewayScheduleCalendarEdges(t *testing.T) {
	for _, tc := range []struct {
		name, at      string
		market        marketcal.Market
		before, after time.Duration
		want          bool
	}{
		{"Tokyo lunch", "2026-09-14T03:00:00Z", marketcal.MarketJPTSE, 0, 0, true},
		{"HK morning", "2026-09-14T02:00:00Z", marketcal.MarketHKHKEX, 0, 0, true},
		{"HK holiday", "2026-10-01T02:00:00Z", marketcal.MarketHKHKEX, 0, 0, false},
		{"weekend", "2026-09-19T12:00:00Z", marketcal.MarketUSEquity, 0, 0, false},
		{"before DST US open", "2026-03-06T14:00:00Z", marketcal.MarketUSEquity, 0, 0, false},
		{"after DST US open", "2026-03-09T14:00:00Z", marketcal.MarketUSEquity, 0, 0, true},
		{"early close", "2026-11-27T18:30:00Z", marketcal.MarketUSEquity, 0, 0, false},
		{"early close postwork", "2026-11-27T18:30:00Z", marketcal.MarketUSEquity, 0, time.Hour, true},
		{"preparation", "2026-09-14T12:30:00Z", marketcal.MarketUSEquity, time.Hour, 0, true},
		{"exact close", "2026-09-14T20:00:00Z", marketcal.MarketUSEquity, 0, 0, false},
		{"calendar expired", "2028-02-01T22:00:00Z", marketcal.MarketHKHKEX, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := scheduleTime(t, tc.at)
			v := compileGatewaySchedule(now, []marketcal.Market{tc.market}, tc.before, tc.after, false)
			if got := v.required(now, now); got != tc.want {
				t.Fatalf("required=%t want=%t", got, tc.want)
			}
		})
	}
}

func TestGatewayScheduleUnknownExpiryAndCrossing(t *testing.T) {
	now := scheduleTime(t, "2026-09-14T13:00:00Z")
	v := compileGatewaySchedule(now, []marketcal.Market{marketcal.MarketUSEquity}, 0, 0, false)
	if v.required(now, now) {
		t.Fatal("before duty")
	}
	if !v.required(now, now.Add(30*time.Minute)) {
		t.Fatal("crossing opening hidden")
	}
	if !v.required(now, now.Add(time.Hour)) {
		t.Fatal("interval reaching into the session hidden")
	}
	if !v.required(now.Add(-13*time.Hour), now) {
		t.Fatal("old recovery interval treated known")
	}
	if !v.required(now, now.Add(-time.Second)) {
		t.Fatal("clock rollback hidden")
	}
	v.unknown = true
	if !v.required(now, now) {
		t.Fatal("unknown quiet")
	}
	v = nil
	if !v.required(now, now) {
		t.Fatal("nil quiet")
	}
}

func TestGatewayScheduleQuietEpisodePromotesAndRecovers(t *testing.T) {
	now := scheduleTime(t, "2026-09-14T13:29:00Z")
	var out bytes.Buffer
	s := &Server{cfg: &config.Resolved{Daemon: config.Daemon{LogCalendarMode: "scheduled"}}, logger: NewLogger(&out, "info"), now: func() time.Time { return now }}
	s.gateway.gatewaySchedule.view.Store(compileGatewaySchedule(now, []marketcal.Market{marketcal.MarketUSEquity}, 0, 0, false))
	s.logGatewayUnavailable("synthetic unavailable")
	if strings.Contains(out.String(), "level=WARN") {
		t.Fatal("quiet incident warned")
	}
	now = now.Add(time.Minute)
	s.logGatewayUnavailable("synthetic unavailable")
	if strings.Count(out.String(), "level=WARN") != 1 {
		t.Fatal("opening did not promote immediately")
	}
	s.logGatewayRecovered()
	if strings.Count(out.String(), "level=WARN") != 2 {
		t.Fatal("recovery of required incident hidden")
	}
}

func TestGatewayScopeDoesNotGuessFromSymbolOrCurrency(t *testing.T) {
	for _, c := range []ibkrlib.Contract{{SecType: "STK", Exchange: "SMART", Currency: "USD"}, {SecType: "OPT", Exchange: "CBOE"}, {SecType: "FUT", Exchange: "CME"}, {SecType: "STK", PrimaryExch: "UNKNOWN", Exchange: "NYSE"}} {
		if _, ok := loggingPositionMarket(c); ok {
			t.Fatal("guessed unsupported hours")
		}
	}
	for _, v := range []string{"SEHK", "TSEJ"} {
		if _, ok := loggingPositionMarket(ibkrlib.Contract{SecType: "STK", PrimaryExch: v}); !ok {
			t.Fatal("Asian identity ignored")
		}
	}
}

// The configured declaration is the duty statement: option, future, cash and
// SMART-only inventory neither widens nor vetoes it; a recognised venue widens.
func TestGatewayScheduleDeclarationWinsOverUnsupportedInventory(t *testing.T) {
	markets := []marketcal.Market{marketcal.MarketUSEquity}
	for _, c := range []ibkrlib.Contract{{SecType: "OPT", Exchange: "CBOE"}, {SecType: "FUT", Exchange: "CME"}, {SecType: "STK", Exchange: "SMART"}, {SecType: "CASH", Exchange: "IDEALPRO"}} {
		markets = widenLoggingMarkets(markets, c)
	}
	if len(markets) != 1 {
		t.Fatalf("unsupported inventory changed the declaration: %v", markets)
	}
	markets = widenLoggingMarkets(markets, ibkrlib.Contract{SecType: "STK", PrimaryExch: "IBIS"})
	if !slices.Contains(markets, marketcal.MarketDEXetra) {
		t.Fatal("recognised venue did not widen the declaration")
	}
	// Saturday 02:00 CEST with that scope is off duty.
	now := scheduleTime(t, "2026-10-03T00:00:00Z")
	v := compileGatewaySchedule(now, markets, 2*time.Hour, 90*time.Minute, false)
	if v.required(now, now) {
		t.Fatal("off-duty weekend outage required")
	}
}

func TestGatewayScheduleWorkerShutdownAndConservativeDefault(t *testing.T) {
	for _, mode := range []string{"", "scheduled"} {
		s := &Server{cfg: &config.Resolved{Daemon: config.Daemon{LogCalendarMode: mode}}, now: time.Now}
		ctx, cancel := context.WithCancel(context.Background())
		s.startGatewaySchedule(ctx)
		cancel()
		s.gateway.gatewaySchedule.wg.Wait()
		now := time.Now()
		if mode == "" {
			if !s.gatewayLogRequired(now, now) {
				t.Fatal("conservative mode quieted")
			}
			continue
		}
		// The scheduled worker publishes the declaration's calendar before it
		// waits on its ticker, and that calendar alone decides: no connector,
		// session or inventory is needed for the decision.
		if s.gateway.gatewaySchedule.view.Load() == nil {
			t.Fatal("scheduled worker published no view before shutdown")
		}
		markets := s.cfg.Daemon.GatewayLogMarkets()
		for _, m := range []marketcal.Market{marketcal.MarketUSEquity, marketcal.MarketUSOptions} {
			if !slices.Contains(markets, m) {
				markets = append(markets, m)
			}
		}
		before, after := s.cfg.Daemon.GatewayLogPadding()
		if want := compileGatewaySchedule(now, markets, before, after, false).required(now, now); s.gatewayLogRequired(now, now) != want {
			t.Fatalf("scheduled decision = %t, calendar says %t", !want, want)
		}
	}
}

func BenchmarkGatewayScheduleDecision(b *testing.B) {
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	s := &Server{cfg: &config.Resolved{Daemon: config.Daemon{LogCalendarMode: "scheduled"}}}
	s.gateway.gatewaySchedule.view.Store(compileGatewaySchedule(now, marketcal.AllMarkets(), 6*time.Hour, 4*time.Hour, false))
	b.ReportAllocs()
	for b.Loop() {
		s.gatewayLogRequired(now, now)
	}
}

func TestGatewayScheduleRejectsSuccessorAndObsoletePublication(t *testing.T) {
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	first, second := &ibkrlib.Connector{}, &ibkrlib.Connector{}
	s := &Server{cfg: &config.Resolved{Daemon: config.Daemon{LogCalendarMode: "scheduled"}}, connector: second, connectorEpoch: 2}
	v := compileGatewaySchedule(now, marketcal.AllMarkets(), 0, 0, false)
	if s.publishGatewaySchedule(first, 1, v) || s.publishGatewaySchedule(second, 1, v) {
		t.Fatal("obsolete publication accepted")
	}
	if !s.gatewayLogRequired(now, now) {
		t.Fatal("unpublished schedule enabled quieting")
	}
	if !s.publishGatewaySchedule(second, 2, v) {
		t.Fatal("current publication rejected")
	}
}

// Scheduled mode quiets an off-duty outage on the declaration alone: a
// weekend outage with no connector, no session and no inventory is still
// off duty. The missing inventory once kept every such outage at WARN, which
// is what the mode was configured to stop.
func TestGatewayScheduleQuietsWithoutInventoryEvidence(t *testing.T) {
	now := scheduleTime(t, "2026-10-04T07:30:00Z") // Sunday 09:30 CEST
	var out bytes.Buffer
	s := &Server{cfg: &config.Resolved{Daemon: config.Daemon{LogCalendarMode: "scheduled"}}, logger: NewLogger(&out, "info"), now: func() time.Time { return now }}
	s.gateway.gatewaySchedule.view.Store(compileGatewaySchedule(now, []marketcal.Market{marketcal.MarketUSEquity}, 2*time.Hour, 90*time.Minute, false))
	s.logGatewayUnavailable("TWS accepts connections and resets them before the API handshake")
	if !strings.Contains(out.String(), "level=INFO") || strings.Contains(out.String(), "level=WARN") {
		t.Fatalf("off-duty outage without inventory not quiet: %s", out.String())
	}
}

// The real dial loop keeps an off-duty outage quiet. Each candidate attempt
// used to clear the published view, so the failure logged right after it read
// "no schedule" and warned every 15 minutes through the night.
func TestGatewayScheduleQuietSurvivesTheDialLoop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	stubIBKRProcess(t, gatewayProcess)
	var clock atomic.Int64
	clock.Store(scheduleTime(t, "2026-10-04T22:24:00Z").UnixNano()) // Monday 00:24 CEST
	var out lockedBuffer
	s := newTestServer(t)
	s.cfg.Gateway.Port = nil
	s.cfg.Daemon = config.Daemon{LogCalendarMode: "scheduled", LogMarkets: []string{"us_equity"}, LogBeforeOpenMinutes: new(120), LogAfterCloseMinutes: new(90)}
	s.logger = NewLogger(&out, "info")
	s.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.startGatewaySchedule(ctx)
	s.gateway.gatewaySchedule.wg.Wait()
	ep := discover.Endpoint{Host: "127.0.0.1", Port: port, ClientID: 93, PortOrigin: discover.OriginDiscovered}
	for range 2 {
		s.connectWithFailover(t.Context(), ep)
		clock.Add(int64(15*time.Minute + time.Second))
	}
	logged := out.String()
	if strings.Count(logged, "Gateway unavailable") != 2 || strings.Contains(logged, "level=WARN") {
		t.Fatalf("off-duty dial failures not quiet:\n%s", logged)
	}
	if s.gateway.gatewaySchedule.view.Load() == nil {
		t.Fatal("dial loop cleared the published schedule")
	}
}
