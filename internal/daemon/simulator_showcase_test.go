// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestSimulatedShowcaseRegimeSourcesNonFlatWaveform(t *testing.T) {
	t.Parallel()
	src := simulatedShowcaseRegimeSources()
	for _, id := range []string{regimecore.FREDSeriesHYOAS, regimecore.FREDSeriesIGOAS, regimecore.FREDSeriesCP3M, regimecore.FREDSeriesTBill3M} {
		pts, err := src.Official(t.Context(), id)
		if err != nil || len(pts) != 400 {
			t.Fatalf("series %s: len=%d err=%v", id, len(pts), err)
		}
		if pts[0].Value == pts[len(pts)-1].Value && pts[len(pts)-15].Value == pts[len(pts)-1].Value {
			t.Fatalf("series %s remained completely flat: %+v", id, pts[:5])
		}
	}
	for name, fn := range map[string]func(context.Context) ([]regimecore.SeriesPoint, error){
		"vvix":  src.VVIX,
		"vix3m": src.VIX3M,
	} {
		pts, err := fn(t.Context())
		if err != nil || len(pts) != 400 {
			t.Fatalf("%s: len=%d err=%v", name, len(pts), err)
		}
		if pts[len(pts)-15].Value == pts[len(pts)-1].Value {
			t.Fatalf("%s remained flat", name)
		}
	}
}

func TestSimulatorEdgeRequiresFlexUnlessSeededLocally(t *testing.T) {
	dir := privateTestDir(t)
	stateDir := filepath.Join(dir, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)

	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	port := 50123
	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Gateway: config.Gateway{Account: SimulatorAccount, Port: &port}},
		coreStore: store,
		now:       func() time.Time { return now },
		sim: simulatorRuntime{
			simulator: true,
		},
	}
	edgeReq := &rpc.Request{Method: rpc.MethodEdgeSnapshot, Params: json.RawMessage(`{}`)}

	// Empty simulator store keeps Flex setup required.
	if srv.simulatorLocalStatementsLoaded(t.Context()) {
		t.Fatal("empty store should not report local statements loaded")
	}
	if err := srv.rebuildEdgePublication(t.Context()); err != nil {
		t.Fatal(err)
	}
	res, _, err := srv.edgeSnapshotResult(t.Context(), edgeReq)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != rpc.EdgeStateActionRequired || res.Reason != "flex_configuration_required" {
		t.Fatalf("unseeded simulator edge = state %q reason %q; want flex_configuration_required", res.State, res.Reason)
	}

	// Seed synthetic statement XML via XDG_STATE_HOME and run the startup projection loader.
	stmtDir := filepath.Join(stateDir, "ibkr", "statements")
	if err := os.MkdirAll(stmtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	xmlBody := `<FlexQueryResponse><FlexStatements><FlexStatement accountId="U1234567" fromDate="20260401" toDate="20260823" whenGenerated="20260824;010000">
<Trades>
<Trade accountId="U1234567" assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNA" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t1" ibOrderID="o1" ibExecID="e1" transactionID="x1" dateTime="20260601;150000" tradeDate="20260601" tradeTime="150000" buySell="BUY" quantity="100" tradePrice="42" proceeds="-4200" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="4201" fifoPnlRealized="0" mtmPnl="0" closePrice="42" netCash="-4201" levelOfDetail="EXECUTION" />
<Trade accountId="U1234567" assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNA" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t2" ibOrderID="o2" ibExecID="e2" transactionID="x2" dateTime="20260701;150000" tradeDate="20260701" tradeTime="150000" buySell="SELL" quantity="100" tradePrice="48" proceeds="4800" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="C" cost="0" fifoPnlRealized="600" mtmPnl="0" closePrice="48" netCash="4799" levelOfDetail="EXECUTION" />
</Trades>
<SecuritiesInfo><SecurityInfo assetCategory="STK" currency="USD" symbol="SYNA" description="SYNTHETIC A INC" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NASDAQ" /></SecuritiesInfo>
<OpenPositions></OpenPositions><OptionEAE></OptionEAE><CorporateActions></CorporateActions><Transfers></Transfers><CashTransactions></CashTransactions>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260401" total="100000"/><EquitySummaryByReportDateInBase reportDate="20260823" total="100600"/></EquitySummaryInBase>
<ConversionRates><ConversionRate dateTime="20260823;000000" fromCurrency="USD" toCurrency="USD" rate="1" /></ConversionRates>
</FlexStatement></FlexStatements></FlexQueryResponse>`
	if err := os.WriteFile(filepath.Join(stmtDir, "flex-showcase.xml"), []byte(xmlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}

	srv.testSeams.edgeFetchBarsFn = func(_ context.Context, _ ibkrlib.Contract, _ int) ([]ibkrlib.HistoricalBar, error) {
		var bars []ibkrlib.HistoricalBar
		for d := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC); !d.After(now); d = d.AddDate(0, 0, 1) {
			if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
				continue
			}
			bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Close: 45 + float64(len(bars))*0.1})
		}
		return bars, nil
	}
	srv.testSeams.edgeFetchMarketBarsFn = func(_ context.Context, _ string, _ int) ([]ibkrlib.HistoricalBar, error) {
		var bars []ibkrlib.HistoricalBar
		for d := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC); !d.After(now); d = d.AddDate(0, 0, 1) {
			if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
				continue
			}
			bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Close: 500})
		}
		return bars, nil
	}

	if !srv.simulatorLocalStatementsLoaded(t.Context()) {
		t.Fatal("seeded store did not report local statements loaded")
	}
	if err := srv.rebuildEdgePublication(t.Context()); err != nil {
		t.Fatal(err)
	}
	res, _, err = srv.edgeSnapshotResult(t.Context(), edgeReq)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != rpc.EdgeStateCurrent {
		t.Fatalf("seeded simulator edge = state %q reason %q; want current", res.State, res.Reason)
	}
	if levels, err := srv.handleEdgeLevels(t.Context(), &rpc.Request{Method: rpc.MethodEdgeLevels, Params: json.RawMessage(`{}`)}); err != nil || levels.Reason == "flex_configuration_required" {
		t.Fatalf("handleEdgeLevels with seeded simulator: levels=%+v err=%v", levels, err)
	}
	if replay, err := srv.handleEdgeReplay(t.Context(), &rpc.Request{Method: rpc.MethodEdgeReplay, Params: json.RawMessage(`{}`)}); err != nil || replay.Reason == "flex_configuration_required" {
		t.Fatalf("handleEdgeReplay with seeded simulator: replay=%+v err=%v", replay, err)
	}
}
