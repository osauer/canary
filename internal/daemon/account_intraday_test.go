// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/accountday"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestAccountIntradaySampleAdmitsOnlyAProvenRequestReadInsideTheSession(t *testing.T) {
	sess := usEquitySession(t, "2026-10-23")
	scope := stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}
	value := 200000.0
	good := accountSnapshot{
		raw:        &broker.AccountSummary{NetLiquidation: &value, BaseCurrency: "eur", BaseCurrencyProvenance: broker.BaseCurrencyExplicitTag},
		provenance: broker.ProvenanceRequest,
		observedAt: sess.Open.Add(2 * time.Minute),
		source:     accountSnapshotSource{scope: scope},
	}
	point, currency, ok := accountIntradaySample(sess, scope, good)
	if !ok || currency != "EUR" || point.Value != value || !point.At.Equal(good.observedAt) {
		t.Fatalf("admissible read refused: %+v %q %v", point, currency, ok)
	}
	zero, nan := 0.0, 0.0
	nan = nan / nan
	for name, mutate := range map[string]func(*accountSnapshot){
		"cached fallback":   func(s *accountSnapshot) { s.provenance = broker.ProvenanceCachedFallback },
		"no value":          func(s *accountSnapshot) { s.raw.NetLiquidation = nil },
		"zero value":        func(s *accountSnapshot) { s.raw.NetLiquidation = &zero },
		"not a number":      func(s *accountSnapshot) { s.raw.NetLiquidation = &nan },
		"unproven currency": func(s *accountSnapshot) { s.raw.BaseCurrencyProvenance = broker.BaseCurrencyUnknown },
		"other scope": func(s *accountSnapshot) {
			s.source.scope = stateio.BrokerScope{Account: "DU7654321", Mode: rpc.AccountModePaper}
		},
		"before the open":      func(s *accountSnapshot) { s.observedAt = sess.Open.Add(-time.Second) },
		"at the close":         func(s *accountSnapshot) { s.observedAt = sess.Close },
		"no observation clock": func(s *accountSnapshot) { s.observedAt = time.Time{} },
	} {
		snap := good
		raw := *good.raw
		snap.raw = &raw
		mutate(&snap)
		if _, _, ok := accountIntradaySample(sess, scope, snap); ok {
			t.Errorf("%s: read admitted as a sample", name)
		}
	}
	weekend := sess
	weekend.State = marketcal.StateClosed
	if _, _, ok := accountIntradaySample(weekend, scope, good); ok {
		t.Error("a closed day admitted a sample")
	}
}

func TestAccountIntradayHandlerStates(t *testing.T) {
	s := newTestServer(t)
	friday := usEquitySession(t, "2026-10-23")
	now := friday.Open.Add(time.Hour)
	s.now = func() time.Time { return now }
	req := &rpc.Request{Method: rpc.MethodAccountIntraday}

	res, err := s.handleAccountIntraday(t.Context(), req)
	if err != nil || res.Status != rpc.AccountIntradayUnavailable || res.Reason == "" || len(res.Sessions) != 0 {
		t.Fatalf("unresolved scope = %+v, %v", res, err)
	}
	s.cfg.Gateway.Account = "U1234567"
	if res, _ = s.handleAccountIntraday(t.Context(), req); res.Status != rpc.AccountIntradayUnavailable {
		t.Fatalf("unbound store read as available: %+v", res)
	}
	store := newStateStore(t)
	if err := s.accounts.accountIntraday.Bind(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	res, err = s.handleAccountIntraday(t.Context(), req)
	if err != nil || res.Status != rpc.AccountIntradayAvailable || res.Sessions == nil || len(res.Sessions) != 0 {
		t.Fatalf("nothing recorded yet = %+v, %v", res, err)
	}
	if res.MarketSession == nil || !res.MarketSession.IsOpen || res.MarketSession.Date != "2026-10-23" {
		t.Fatalf("market session = %+v", res.MarketSession)
	}
	key := accountday.SourceKey(accountday.ScopeSource(s.currentBrokerStateScope()))
	if _, err := s.accounts.accountIntraday.Record(t.Context(), key, friday, "EUR", rpc.AccountIntradayPoint{At: friday.Open.Add(time.Minute), Value: 100}, now); err != nil {
		t.Fatal(err)
	}
	res, _ = s.handleAccountIntraday(t.Context(), req)
	raw, _ := json.Marshal(res)
	if len(res.Sessions) != 1 || len(res.Sessions[0].Points) != 1 || bytes.Contains(raw, []byte("U1234567")) {
		t.Fatalf("recorded session = %s", raw)
	}
	if _, err := s.handleAccountIntraday(t.Context(), &rpc.Request{Method: rpc.MethodAccountIntraday, Params: json.RawMessage(`{"account":"U1"}`)}); err == nil {
		t.Fatal("caller-supplied scope accepted")
	}
}

func usEquitySession(t *testing.T, date string) marketcal.Session {
	t.Helper()
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, day.Add(17*time.Hour))
	if err != nil || sess.State != marketcal.StateRegular || sess.Date != date {
		t.Fatalf("session %s = %+v, %v", date, sess, err)
	}
	return sess
}
