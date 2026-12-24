// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

func TestContractCacheRetainsOnlyNonexpiredOptionsInDaemonAuthority(t *testing.T) {
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	authority := coreContractCacheAuthority{store: core}
	live := ibkrlib.ContractDetailsLite{ConID: 123456, Symbol: "SYNTH", SecType: "OPT", TradingClass: "SYNTH", Expiry: "20991016", Strike: 100, Right: "C"}
	expired := live
	expired.Expiry = "20000121"
	liveKey := "SYNTH|SYNTH|20991016|100.000000|C"
	expiredKey := "SYNTH|SYNTH|20000121|100.000000|C"
	raw, err := json.Marshal(map[string]any{"version": 3, "as_of": time.Now().UTC(), "contracts": map[string]ibkrlib.ContractDetailsLite{}, "options": map[string]ibkrlib.ContractDetailsLite{liveKey: live, expiredKey: expired}})
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.SaveContractCache(raw, time.Now()); err != nil {
		t.Fatal(err)
	}
	cache := ibkrlib.NewContractStore(t.TempDir())
	if err := cache.UseAuthority(authority); err != nil {
		t.Fatal(err)
	}
	// A connection transition supplies no options; expiry GC still runs.
	if err := cache.SaveRetainingOptions(map[string]ibkrlib.ContractDetailsLite{}, nil, "synthetic"); err != nil {
		t.Fatal(err)
	}
	restarted := ibkrlib.NewContractStore(t.TempDir())
	if err := restarted.UseAuthority(authority); err != nil {
		t.Fatal(err)
	}
	options, err := restarted.LoadOptions()
	if err != nil || len(options) != 1 || options[liveKey].ConID != live.ConID {
		t.Fatalf("durable options after empty save: count=%d err=%v", len(options), err)
	}
	payload, ok, err := authority.LoadContractCache()
	if err != nil || !ok {
		t.Fatal("missing authority")
	}
	var envelope struct {
		Options map[string]ibkrlib.ContractDetailsLite `json:"options"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	if _, ok := envelope.Options[expiredKey]; ok {
		t.Fatal("expired hint retained in durable state")
	}
}

func TestGammaPrewarmRetainsTypedRejectionClassification(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{{200, gammaLegFailureContractMissing}, {321, gammaLegFailureContractMissing}, {354, gammaLegFailureEntitlement}} {
		err := fmt.Errorf("route attempts exhausted: %w", &ibkrlib.ContractDetailsRequestError{Code: tc.code})
		if got := classifyGammaLegFailure(err); got != tc.want {
			t.Fatalf("code %d: %s, want %s", tc.code, got, tc.want)
		}
	}
}

// Per-leg resolution asks the same routes without observing rejections, so an
// uncached leg of a rejected expiry would wait out every route timeout and count
// towards the throttle abort of the whole compute.
func TestGammaPrewarmRejectionBlocksPerLegFallback(t *testing.T) {
	for _, code := range []int{200, 354} {
		rejection := &ibkrlib.ContractDetailsRequestError{Code: code}
		// The shape prewarmOneExpiry returns once every route is rejected.
		err := fmt.Errorf("prewarm SYNTH 20991016 class=SYNTH route attempts SMART[0s: %v],CBOE[0s: %v]: %w", rejection, rejection, rejection)
		blocked := gammaPrewarmFailureBlocksFallback(err)
		if !blocked || keepGammaJobAfterPrewarm(false, false, blocked) || !keepGammaJobAfterPrewarm(false, true, blocked) {
			t.Fatalf("code %d: blocked=%v; uncached legs must drop, cached legs stay", code, blocked)
		}
	}
	if gammaPrewarmFailureBlocksFallback(errors.New("prewarm SYNTH 20991016 class=SYNTH: pacing violation")) {
		t.Fatal("an untyped pacing failure blocked per-leg fallback")
	}
}

func TestStartShutdownFlushesContractCacheBeforeStoppingConnectors(t *testing.T) {
	sim := twssim.Start(t, twssim.Options{})
	dir := privateTestDir(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	tlsFalse := false
	port := sim.Port()
	cfg := &config.Resolved{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: &port, ClientID: new(37), Account: twssim.DefaultAccount, TLS: &tlsFalse},
	}
	cfg.Daemon.SetIdleTimeout(0)

	sockDir, err := os.MkdirTemp("/tmp", "canary-cc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	dbPath := filepath.Join(dir, "daemon.db")
	srv := New(Options{
		Config:              cfg,
		SocketPath:          filepath.Join(sockDir, "ibkr.sock"),
		Version:             "test",
		Logger:              NewLogger(&bytes.Buffer{}, "error"),
		StateDatabasePath:   dbPath,
		DisableMacroSources: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- srv.Start(ctx)
	}()

	var conn *ibkrlib.Connector
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("Start exited early: %v", err)
		default:
		}
		// The connector is ready before the daemon has taken the handshake as
		// done, and a cancel in between drops the candidate with its cache.
		// The account subscription is sent once it is kept.
		if sim.Recorder().Counts()["reqAccountUpdates"] > 0 {
			conn = srv.gatewayConnector()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if conn == nil {
		cancel()
		t.Fatal("primary connector never became ready")
	}
	conn.SeedContractDetails("SYNTHSHUT", ibkrlib.ContractDetailsLite{ConID: 884422, Symbol: "SYNTHSHUT", SecType: "STK", Exchange: "SMART", Currency: "USD"})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after cancellation")
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); srv.Stop() }()
	go func() { defer wg.Done(); srv.Stop() }()
	wg.Wait()

	reopened, err := corestore.Open(t.Context(), corestore.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("reopen daemon.db: %v", err)
	}
	defer reopened.Close()
	store := ibkrlib.NewContractStore("")
	if err := store.UseAuthority(coreContractCacheAuthority{store: reopened}); err != nil {
		t.Fatalf("UseAuthority: %v", err)
	}
	loaded, _, err := store.Load()
	if err != nil {
		t.Fatalf("Load contract cache after shutdown: %v", err)
	}
	if loaded["SYNTHSHUT"].ConID != 884422 {
		t.Fatalf("final shutdown lost resolved contract cache: got %+v", loaded)
	}
}
