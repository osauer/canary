// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The save pace of a followed intraday chart, from the broker's bars to the
// database. A read that brings no new bar is not stored, however old the
// stored copy; a new bar is stored once the copy is half an hour old; the next
// one is served at once and waits for its save; an orderly stop stores it.
//
// The broker's clock and the daemon's are one clock the scenario moves, so no
// bar is waited for. The chart is a Xetra line's: its day is the last 24
// hours, which no midnight cuts. The exchange is shut between its two
// sessions, where time passes and no bar comes.
func TestSimulatedTWSChartBarsWaitForTheirSave(t *testing.T) {
	requireSimTier(t)
	const bar = 5 * time.Minute
	var skew atomic.Int64
	clock := func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	sim := startSim(t, twssim.Options{Book: twssim.EuropeanBook(), Now: clock})
	begin := clock()
	reopen := begin.Add(40 * time.Minute).Truncate(bar).Add(bar)
	marketcal.SimulateSessions(marketcal.MarketDEXetra,
		marketcal.Window{Open: begin.Add(-time.Hour), Close: begin},
		marketcal.Window{Open: reopen, Close: reopen.Add(time.Hour)})
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), sim.Book().Base()); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "daemon.db")
	d, stop := startExitPlanDaemon(t, sim, db, func(s *Server) { s.now = clock })

	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{ConID: 900401, Symbol: "SYNE", SecType: "STK", Exchange: "SMART", PrimaryExch: "IBIS", Currency: "EUR"}, Range: "1D"}
	key, _, err := d.srv.charts().Identity(p)
	if err != nil {
		t.Fatal(err)
	}
	served := func() rpc.MarketHistoryResult {
		t.Helper()
		r, rerr := dispatchJSON[rpc.MarketHistoryResult](t, d.srv, rpc.MethodMarketHistory, p)
		if rerr != nil || r.Cache == nil {
			t.Fatalf("market.history: %+v %+v", rerr, r)
		}
		return r
	}
	// expect holds the newest bar served and the stored document to the step.
	expect := func(step string, core *corestore.Store, newest time.Time, revision int64, stored time.Time) {
		t.Helper()
		doc, ok, err := core.LoadChartCache(t.Context(), key)
		var saved struct {
			Result rpc.MarketHistoryResult `json:"result"`
		}
		if err == nil && ok {
			err = json.Unmarshal(doc.JSON, &saved)
		}
		if err != nil || !ok {
			t.Fatalf("%s: the stored chart: %t %v", step, ok, err)
		}
		if doc.Revision != revision || !saved.Result.End.Equal(stored) {
			t.Fatalf("%s: stored revision %d through %s, want %d through %s", step, doc.Revision, saved.Result.End, revision, stored)
		}
		if core != d.srv.coreStore {
			return
		}
		if r := served(); !r.End.Equal(newest) || r.Cache.PreviousWindow {
			t.Fatalf("%s: served through %s (previous window %t), want %s", step, r.End, r.Cache.PreviousWindow, newest)
		}
		t.Logf("%s: served through %s, stored revision %d through %s", step, newest.UTC().Format(time.TimeOnly), revision, stored.UTC().Format(time.TimeOnly))
	}
	// refreshAt moves the clock to at and runs the refresh worker's pass until
	// the series has been read there.
	refreshAt := func(at time.Time) {
		t.Helper()
		skew.Add(int64(at.Sub(clock())))
		d.waitFor("a chart refresh", 60*time.Second, func() bool {
			d.srv.charts().RefreshDue(t.Context())
			return !served().Cache.FetchedAt.Before(at)
		})
	}

	served()
	closing := begin.Add(-time.Nanosecond).Truncate(bar)
	expect("the first read", d.srv.coreStore, closing, 1, closing)

	refreshAt(begin.Add(31 * time.Minute))
	expect("no new bar", d.srv.coreStore, closing, 1, closing)

	refreshAt(reopen.Add(time.Minute))
	expect("a new bar on a copy over half an hour old", d.srv.coreStore, reopen, 2, reopen)

	// A chart is read again once its last read is five minutes old, so the
	// step is a minute longer than that.
	refreshAt(reopen.Add(2*time.Minute + bar))
	expect("a newer bar within half an hour", d.srv.coreStore, reopen.Add(bar), 2, reopen)

	stop()
	core, err := corestore.Open(t.Context(), corestore.Options{Path: db})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = core.Close() }()
	expect("an orderly stop", core, reopen.Add(bar), 3, reopen.Add(bar))
}
