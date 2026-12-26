// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const (
	levelingLoan  = -20_000.0 // EUR
	levelingFunds = 250_000.0 // USD; the order cap follows the account's value
)

// levelingDesk is a USD account that has borrowed 20,000 EUR and holds
// 250,000 USD, with currency leveling on at the written defaults and both
// stock markets closed, which IDEALPRO's hours do not follow. closed says
// whether IDEALPRO is.
//
// Two inputs have no TWS source and are the scenario's: the interest rates,
// which come from the broker's Flex statements, and IDEALPRO's hours, which
// the simulated calendar does not carry. The hours are read off the clock by
// the conversion's preview alone, so that one read is answered with a midweek
// noon, or a Saturday's, and every other with the wall clock: the scenario
// holds on any day.
func levelingDesk(t *testing.T) (d *simDesk, pair twssim.Instrument, closed *atomic.Bool) {
	t.Helper()
	requireSimTier(t)
	book := twssim.EuropeanBook()
	book.SetCash("EUR", levelingLoan)
	book.SetCash("USD", levelingFunds)
	sim := startSim(t, twssim.Options{Book: book, ClosedMarkets: []string{twssim.MarketUSEquity, twssim.MarketDEXetra}})
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{})
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), book.Base()); err != nil {
		t.Fatal(err)
	}
	enableLeveling(t, filepath.Join(config.PolicyDir(), "protection-policy.toml"))
	port := sim.Port()
	cfg, err := (&config.Config{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: &port, ClientID: new(15), Account: SimulatorAccount, TLS: new(false)},
		Trading: config.Trading{Mode: "live"},
	}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	cfg.CashLedger.URL = "http://127.0.0.1:1/never"
	cfg.Daemon.SetIdleTimeout(0)
	out := &lockedBuffer{}
	srv := New(Options{
		Config: cfg, SocketPath: filepath.Join(dir, "ibkr.sock"), Version: "v3.44.1",
		Logger: NewLogger(out, "info"), StateDatabasePath: filepath.Join(dir, "daemon.db"),
		DisableMacroSources: true, Simulator: true,
	})
	closed = &atomic.Bool{}
	var hoursRead atomic.Int64
	t.Cleanup(func() {
		if hoursRead.Load() == 0 {
			t.Error("no preview read IDEALPRO's hours through previewSessionRefusals, so the scenario did not set them")
		}
	})
	srv.now = func() time.Time {
		if !calledFrom("previewSessionRefusals") {
			return time.Now()
		}
		hoursRead.Add(1)
		if closed.Load() {
			return time.Date(2030, 1, 5, 17, 0, 0, 0, time.UTC) // a Saturday noon in New York
		}
		return time.Date(2030, 1, 9, 17, 0, 0, 0, time.UTC) // a Wednesday noon
	}
	serving := make(chan struct{}, 1)
	srv.testSeams.initialAcceptLoopStartedForTest = func() { serving <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- srv.Start(ctx) }()
	select {
	case <-serving:
	case err := <-started:
		cancel()
		t.Fatalf("daemon stopped at start: %v\n%s", err, out.String())
	case <-time.After(60 * time.Second):
		cancel()
		t.Fatal("daemon did not start")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	d = &simDesk{t: t, sim: sim, srv: srv, log: out}
	d.waitFor("a ready session against the simulator", 30*time.Second, func() bool {
		c := srv.gatewayConnectorForTest()
		return c != nil && c.IsReady() && srv.gateway.postConnectSetupDone.Load()
	})
	d.seedLevelingRates()
	id, ok := book.FXPair("EUR", "USD")
	if !ok {
		t.Fatal("EUR.USD is not listed")
	}
	pair, _ = book.Contract(id)
	return d, pair, closed
}

// calledFrom reports whether a function of that name is among the callers of
// the function that asks.
func calledFrom(name string) bool {
	var pcs [12]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "."+name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// enableLeveling switches the written table on, its numbers as Canary writes
// them.
func enableLeveling(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(raw), "\n[cash.leveling]\nenabled = false\n", "\n[cash.leveling]\nenabled = true\n", 1)
	if text == string(raw) {
		t.Fatal("the protection policy has no [cash.leveling] table switched off")
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedLevelingRates puts measured rates where the engine keeps those it read
// from the statements: the EUR loan costs 6 percent, USD cash earns 1. No
// other currency is rated, so none other pays.
func (d *simDesk) seedLevelingRates() {
	rate := func(loan, cash float64) cashinterest.MeasuredRate {
		return cashinterest.MeasuredRate{Loan: &loan, Cash: &cash, LoanThrough: "2030-01-04", CashThrough: "2030-01-04"}
	}
	c := &d.srv.engines.tradeProposals.levelingRates
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scope, c.at, c.reason, c.through = d.srv.currentBrokerStateScope(), time.Now().Add(-time.Minute), "", "2030-01-04"
	c.rates = map[string]cashinterest.MeasuredRate{"EUR": rate(0.06, 0.02), "USD": rate(0.05, 0.01)}
}

// levelingRead refreshes the proposals and returns the conversion rows and
// each currency's state and reason.
func (d *simDesk) levelingRead() ([]rpc.TradeProposal, map[string]string) {
	d.t.Helper()
	snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](d.t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
	if rerr != nil {
		d.t.Fatalf("trade_proposals.refresh: %+v", rerr)
	}
	states := map[string]string{}
	if len(snap.Blockers) > 0 {
		states["blocked"] = firstTradingBlockerMessage(snap.Blockers)
	}
	if st := snap.CurrencyLeveling; st != nil {
		for _, c := range st.Currencies {
			states[c.Currency] = c.State + ": " + c.Reason
		}
	}
	return slices.DeleteFunc(snap.Proposals, func(p rpc.TradeProposal) bool { return p.CurrencyLeveling == nil }), states
}

func (d *simDesk) levelingRow() rpc.TradeProposal {
	d.t.Helper()
	var row rpc.TradeProposal
	var last string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		rows, states := d.levelingRead()
		if len(rows) == 1 {
			return rows[0]
		}
		last = fmt.Sprintf("%d rows, %v, policy %+v", len(rows), states, d.srv.policies.protectionPolicies.Status())
	}
	d.t.Fatalf("no conversion proposed: %s", last)
	return row
}

func (d *simDesk) levelingPrepare(p rpc.TradeProposal) rpc.TradeProposalPrepareResult {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.TradeProposalPrepareResult](d.t, d.srv, rpc.MethodTradeProposalsPrepare, rpc.TradeProposalPreviewParams{Key: p.Key, Revision: p.Revision})
	if rerr != nil {
		d.t.Fatalf("trade.proposals.prepare: %+v", rerr)
	}
	return res
}

func (d *simDesk) levelingSubmit(p rpc.TradeProposal, ref string) rpc.TradeProposalSubmitResult {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.TradeProposalSubmitResult](d.t, d.srv, rpc.MethodTradeProposalsSubmit, rpc.TradeProposalSubmitParams{PreparedRef: ref, Key: p.Key, Revision: p.Revision, FastPath: true, Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("trade_proposals.submit: %+v", rerr)
	}
	return res
}

// A borrowed currency is repaid end to end: the row on the pair the broker
// resolves, the owner's one approval, the one CASH limit for the day on
// IDEALPRO as the broker reads it, and both currencies' cash moved at the
// broker, whose EUR then stands between zero and the cushion. The order
// record follows the fill and nothing more is proposed.
func TestSimulatedTWSCurrencyLevelingRepaysALoan(t *testing.T) {
	d, pair, _ := levelingDesk(t)
	book := d.sim.Book()
	row := d.levelingRow()
	if row.Contract.ConID != pair.ConID || row.Action != rpc.OrderActionBuy || row.Quantity < 20_000 || len(row.Blockers) != 0 {
		t.Fatalf("row %+v", row)
	}
	prepared := d.levelingPrepare(row)
	if !prepared.Accepted || prepared.PreparedRef == "" {
		t.Fatalf("prepare %+v", prepared.Blockers)
	}
	if len(d.realPlaces()) != 0 || len(d.allPlaces()) == 0 {
		t.Fatalf("the preparation sent %d orders and %d WhatIf", len(d.realPlaces()), len(d.allPlaces()))
	}
	usd := book.Cash("USD")
	res := d.levelingSubmit(row, prepared.PreparedRef)
	if !res.Accepted || res.Place == nil {
		t.Fatalf("submit %q %+v", res.Message, res.Blockers)
	}
	view := d.waitStatus(res.Place.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })

	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("%d orders at the broker", len(sent))
	}
	o, qty := sent[0], float64(row.Quantity)
	// The limit is the mid, 1.08, moved 2 basis points up and snapped down.
	if o.SecType != "CASH" || o.Symbol != "EUR" || o.Currency != "USD" || o.Exchange != "IDEALPRO" || o.ConID != pair.ConID || o.Action != "BUY" || o.Quantity != qty ||
		o.OrderType != "LMT" || o.TIF != "DAY" || math.Abs(o.LimitPrice-1.0802) > 1e-9 || o.OutsideRTH || !o.Transmit || o.WhatIf || o.Account != SimulatorAccount || o.OrderRef != res.Place.OrderRef {
		t.Fatalf("the conversion as the broker reads it: %+v", o)
	}
	fills := book.Executions()
	if len(fills) != 1 || fills[0].Exchange != "IDEALPRO" || fills[0].Shares != qty || fills[0].Price > o.LimitPrice || view.Filled != qty || view.AvgFillPrice != fills[0].Price {
		t.Fatalf("fills %+v, order record %s", fills, orderLine(view))
	}
	if eur := book.Cash("EUR"); eur != levelingLoan+qty || eur < 0 || eur*1.08 > 250 {
		t.Fatalf("EUR at the broker %v after buying %v", eur, qty)
	}
	if got, want := book.Cash("USD"), usd-qty*fills[0].Price-fills[0].Fee; math.Abs(got-want) > 1e-6 {
		t.Fatalf("USD at the broker %v, want %v", got, want)
	}
	if _, held := book.Position(pair.ConID); held {
		t.Fatal("the conversion opened a position")
	}
	d.waitFor("the repaid loan in the plan", 30*time.Second, func() bool {
		rows, states := d.levelingRead()
		return len(rows) == 0 && strings.Contains(states["EUR"], "EUR is not borrowed")
	})
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d orders at the broker", n)
	}
}

// Conversions that must not happen. A market wider than the slippage bound
// and a closed IDEALPRO refuse the preview, before any WhatIf; a conversion
// already working, entered in TWS, holds the loan; and one the broker rejects
// moves no cash and ends its record.
func TestSimulatedTWSCurrencyLevelingRefusals(t *testing.T) {
	d, pair, closed := levelingDesk(t)
	book := d.sim.Book()
	row := d.levelingRow()

	if err := d.sim.SetSpread(pair.ConID, 0.1); err != nil { // 5 bp either side of the mid
		t.Fatal(err)
	}
	if res := d.levelingPrepare(row); res.Accepted || res.PreparedRef != "" || !hasBlockerCode(res.Blockers, currencyLevelingWideQuoteCode) {
		t.Errorf("a wide market: %+v", res.Blockers)
	}
	if err := d.sim.SetSpread(pair.ConID, 0); err != nil {
		t.Fatal(err)
	}

	closed.Store(true)
	if res := d.levelingPrepare(d.levelingRow()); res.Accepted || res.PreparedRef != "" || !hasBlockerCode(res.Blockers, previewMarketClosedCode) {
		t.Errorf("with IDEALPRO closed: %+v", res.Blockers)
	}
	closed.Store(false)
	if n := len(d.allPlaces()); n != 0 {
		t.Fatalf("refused previews sent %d orders or WhatIf", n)
	}

	row = d.levelingRow()
	prepared := d.levelingPrepare(row)
	if !prepared.Accepted {
		t.Fatalf("prepare %+v", prepared.Blockers)
	}
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultReject})
	res := d.levelingSubmit(row, prepared.PreparedRef)
	if res.Place == nil {
		t.Fatalf("submit %q %+v", res.Message, res.Blockers)
	}
	d.waitStatus(res.Place.OrderRef, func(v rpc.OrderView) bool { return !v.Open && v.Filled == 0 })
	if len(d.realPlaces()) != 1 || len(book.Executions()) != 0 || book.Cash("EUR") != levelingLoan || book.Cash("USD") != levelingFunds {
		t.Fatalf("a rejected conversion: %d orders, fills %+v, EUR %v, USD %v", len(d.realPlaces()), book.Executions(), book.Cash("EUR"), book.Cash("USD"))
	}

	if _, err := d.sim.AddOutsideOrder(pair.ConID, "BUY", 5000, 1.05); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the loan held by the working conversion", 30*time.Second, func() bool {
		rows, states := d.levelingRead()
		return len(rows) == 0 && strings.Contains(states["EUR"], "already working at the broker")
	})
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d orders at the broker, want the rejected one alone", n)
	}
}
