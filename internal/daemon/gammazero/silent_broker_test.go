// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A TWS that accepts a request and never answers it must not hold shutdown.
// The compute waits for the option chain with a budget of 45 seconds; Wait
// ends that wait instead of sitting it out.
func TestGammaWaitDoesNotSitOutASilentBroker(t *testing.T) {
	sim := twssim.Start(t, twssim.Options{DefinitionDelay: time.Hour})
	base := ibkrlib.DefaultConfig()
	base.Host = "127.0.0.1"
	base.Port = sim.Port()
	base.ClientID = 41
	base.UseTLS = false
	base.EnableTLSFallback = false
	c := ibkrlib.NewConnector(&ibkrlib.ConnectorConfig{BaseConfig: base})
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	c.SeedContractDetails("SPY", ibkrlib.ContractDetailsLite{Symbol: "SPY", ConID: 756733, SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"})

	log := &gammaCaptureLog{}
	deps := testDeps(log)
	deps.HoldUnderlying = func(ctx context.Context, symbol string) (func(), error) {
		if err := c.SubscribeMarketData(ctx, symbol, nil); err != nil {
			return func() {}, err
		}
		return func() { _ = c.UnsubscribeMarketData(symbol) }, nil
	}
	s := New("", deps)
	if _, err := s.Read(t.Context(), c, rpc.GammaZeroSPXParams{Force: true, Scope: rpc.GammaZeroScopeSPY}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); sim.Recorder().Counts()["reqSecDefOptParams"] == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the compute never asked for the option chain; requests %v, log:\n%s", sim.Recorder().Counts(), log.joined())
		}
	}

	done := make(chan struct{})
	go func() { s.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait sat on a request the broker never answered")
	}
	if s.IsComputing() {
		t.Fatal("a compute is still marked running after Wait")
	}
}
