// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestReportingCostsRequiresConfirmedAccount(t *testing.T) {
	recs := fillQuoteTestRecords()[1:3]
	recs[0].Mode, recs[1].Mode = "disabled", "disabled"
	rt := fillquotes.NewForTest[*orderPreviewBrokerAuthority]()
	rt.RetainForTest("SYNTHETIC_ACCOUNT_A", recs[0])
	rt.RetainForTest("SYNTHETIC_ACCOUNT_B", recs[1])
	srv := &Server{
		accounts: accountRuntime{
			fillQuotes: rt,
		},
	}
	res, err := srv.handleReportingCosts(t.Context(), &rpc.Request{Params: []byte(`{}`)})
	if err == nil || res != nil {
		t.Fatalf("unknown account must refuse report, got %+v, %v", res, err)
	}
}

func TestCostsSurviveTradingAuthorityChangesAndReload(t *testing.T) {
	prior, core := newFillQuoteTestServer(t, filepath.Join(t.TempDir(), "daemon.db"))
	for i, mode := range []string{"live", "disabled", ""} {
		rec := fillQuoteTestRecords()[i]
		rec.Mode = mode
		if err := prior.accounts.fillQuotes.Append("DU1234567", rec); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := fillquotes.Open[*orderPreviewBrokerAuthority](t.Context(), core)
	if err != nil {
		t.Fatal(err)
	}
	s := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModeDisabled})
	s.accounts.fillQuotes = rt
	s.cfg.Gateway.Account = ""
	s.endpoint.Account = ""
	s.testSeams.gatewayAccountForTrading = func() string { return "DU1234567" }
	for _, mode := range []string{config.TradingModeDisabled, config.TradingModePaper} {
		s.cfg.Trading.Mode = mode
		got, err := s.handleReportingCosts(t.Context(), &rpc.Request{Params: []byte(`{}`)})
		if err != nil || len(got.Fills) != 3 || got.Mode != "paper" {
			t.Fatalf("mode=%s result=%+v err=%v", mode, got, err)
		}
	}
	if len(rt.List("DU1234567", "live")) != 0 || len(rt.List("DU7654321", "paper")) != 0 {
		t.Fatal("crossed account or mode")
	}
	captured := fillquotes.FromExecution(ibkrlib.OrderLifecycleEvent{ExecID: "synthetic", Account: "DU1234567"}, rpc.TradingStatus{Mode: "disabled", Account: "DU1234567"}, fillQuoteTestAt)
	if captured.Record.Mode != "paper" {
		t.Fatalf("captured mode=%s", captured.Record.Mode)
	}
	s.testSeams.gatewayAccountForTrading = func() string { return "All" }
	if _, err := s.handleReportingCosts(t.Context(), &rpc.Request{Params: []byte(`{}`)}); err == nil {
		t.Fatal("accepted aggregate account")
	}
}
