// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	if err := core.SaveHeldDocuments(t.Context()); err != nil {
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

// The day of a daemon that is restarted, learns option listings as they are
// asked for and sees listings expire stores the cache about once. A changed
// contract is stored at once, and what waits is served to a reconnect and
// stored within the pace or at the orderly stop.
func TestContractCacheIsStoredOnceADay(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	synctest.Test(t, func(t *testing.T) {
		option := func(expiry string, strike int) (string, ibkrlib.ContractDetailsLite) {
			return fmt.Sprintf("SYNTH|SYNTH|%s|%d.000000|C", expiry, strike),
				ibkrlib.ContractDetailsLite{ConID: 1000 + strike, Symbol: "SYNTH", SecType: "OPT", TradingClass: "SYNTH", Expiry: expiry, Strike: float64(strike), Right: "C"}
		}
		contracts := map[string]ibkrlib.ContractDetailsLite{"SYNTH": {ConID: 7, Symbol: "SYNTH"}}
		options := map[string]ibkrlib.ContractDetailsLite{}
		list := func(expiry string, strike int) {
			key, detail := option(expiry, strike)
			options[key] = detail
		}

		var core *corestore.Store
		var cache *ibkrlib.ContractStore
		start := func() {
			var err error
			if core, err = corestore.Open(t.Context(), corestore.Options{Path: path}); err != nil {
				t.Fatal(err)
			}
			cache = ibkrlib.NewContractStore("")
			if err := cache.UseAuthority(coreContractCacheAuthority{store: core}); err != nil {
				t.Fatal(err)
			}
		}
		stop := func() {
			if err := core.SaveHeldDocuments(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := core.Close(); err != nil {
				t.Fatal(err)
			}
		}
		stored := func() (int64, string) {
			doc, ok, err := core.GetStateDocument(t.Context(), contractAuthorityScope, contractStateKind)
			if err != nil || !ok {
				t.Fatalf("stored cache: ok=%v err=%v", ok, err)
			}
			return doc.Revision, string(doc.JSON)
		}
		run := func(minutes int) {
			for range minutes {
				time.Sleep(contractCacheSaveInterval)
				if err := cache.SaveRetainingOptions(contracts, options, "synthetic"); err != nil {
					t.Fatal(err)
				}
			}
		}

		t.Cleanup(func() { _ = core.Close() })
		start()
		list("19991231", 50) // the bubble starts on this New York day
		list("20991016", 100)
		run(1)
		first, asStored := stored()

		// Restarts that learn nothing store nothing, at the start or the stop.
		for range 3 {
			stop()
			start()
			run(5)
		}
		if revision, raw := stored(); revision != first || raw != asStored {
			t.Fatalf("restarts with an unchanged cache stored it %d times", revision-first)
		}

		// New listings and an expired one wait. A reconnect is served them.
		list("20991016", 110)
		run(60)
		list("20991016", 120)
		run(5 * 60)
		delete(options, "SYNTH|SYNTH|19991231|50.000000|C")
		run(1)
		if revision, _ := stored(); revision != first {
			t.Fatalf("option listings stored the cache %d times within hours of the last save", revision-first)
		}
		served, err := cache.LoadOptions()
		if err != nil || len(served) != 3 {
			t.Fatalf("a reconnect is served %d option listings, want 3 (err %v)", len(served), err)
		}
		// They are stored within the pace though nothing else changes.
		run(24 * 60)
		if revision, raw := stored(); revision != first+1 || !strings.Contains(raw, "|120.000000|") {
			t.Fatalf("after a day the cache was stored %d times, want once with the listings that waited", revision-first)
		}

		// A replaced contract does not wait.
		contracts["SYNTH"] = ibkrlib.ContractDetailsLite{ConID: 8, Symbol: "SYNTH"}
		run(1)
		if revision, raw := stored(); revision != first+2 || !strings.Contains(raw, `"ConID":8,`) {
			t.Fatalf("a replaced contract was not stored at once (%d saves)", revision-first)
		}

		list("20991016", 130)
		run(1)
		stop()
		start()
		if served, err = cache.LoadOptions(); err != nil || len(served) != 4 {
			t.Fatalf("after an orderly stop %d option listings were left, want 4 (err %v)", len(served), err)
		}
		stop()
	})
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
