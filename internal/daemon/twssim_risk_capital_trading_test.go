// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// An account that answers the same figures minute after minute, as on a closed
// market, is read each time but its risk capital state is not saved each time.
// A figure that changes is saved by the next minute, and one still held back
// when the daemon stops is saved at the stop, so the next start reads it.
func TestSimulatedTWSRiskCapitalSavesARepeatedReadingLessOften(t *testing.T) {
	requireSimTier(t)
	sim := startSim(t, twssim.Options{})
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), sim.Book().Base()); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "daemon.db")
	d, stop := startExitPlanDaemon(t, sim, db)
	d.session("us_equity", "closed")
	scope := stateio.BrokerScope{Account: SimulatorAccount, Mode: rpc.AccountModeLive}
	key, err := riskcapital.ScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}

	// The store paces its saves by its own clock, which moves here a minute at
	// a time; readings keep the wall clock's time. A summary is otherwise
	// shared by the reads of 15 seconds.
	store := d.srv.policies.riskCapital
	var ahead atomic.Int64
	store.SetNow(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	snapshots := &d.srv.accounts.accountSnapshots
	snapshots.mu.Lock()
	snapshots.freshFor = time.Millisecond
	snapshots.mu.Unlock()

	saved := func() int64 {
		t.Helper()
		revision, _, _, err := d.srv.coreStore.StateDocumentDigest(t.Context(), key, stateio.StateKindRiskCapital)
		if err != nil {
			t.Fatal(err)
		}
		return revision
	}
	// read has the account read until the state holds a newer reading with the
	// equity the simulated account has.
	read := func(equity float64) {
		t.Helper()
		_, last := store.LastEquityForScope(scope)
		d.waitFor("a newer reading of the account", 20*time.Second, func() bool {
			if _, rerr := dispatchJSON[rpc.AccountResult](t, d.srv, rpc.MethodAccountSummary, struct{}{}); rerr != nil {
				t.Fatalf("account: %+v", rerr)
			}
			got, at := store.LastEquityForScope(scope)
			return at.After(last) && got == equity
		})
	}
	readAMinuteOn := func(equity float64) {
		t.Helper()
		ahead.Add(int64(time.Minute + time.Second))
		read(equity)
	}
	spend := func(equity float64) float64 {
		t.Helper()
		sim.Book().SetCash("USD", sim.Book().Cash("USD")-10)
		sim.PushAccount()
		read(equity - 10)
		return equity - 10
	}

	// The first readings after a start may still bring something new.
	equity, _ := store.LastEquityForScope(scope)
	read(equity)
	d.waitFor("a minute in which nothing new was saved", 20*time.Second, func() bool {
		before := saved()
		readAMinuteOn(equity)
		return saved() == before
	})

	before := saved()
	equity = spend(equity)
	readAMinuteOn(equity)
	changed := saved()
	if changed != before+1 {
		t.Fatalf("a changed figure took the state from revision %d to %d by the next minute, want one save", before, changed)
	}
	for minute := range 3 {
		readAMinuteOn(equity)
		if got := saved(); got != changed {
			t.Fatalf("the same figures were saved again after %d minutes: revision %d, was %d", minute+1, got, changed)
		}
	}
	equity = spend(equity)
	readAMinuteOn(equity)
	if got := saved(); got != changed+1 {
		t.Fatalf("the next changed figure: revision %d by the next minute, want %d", got, changed+1)
	}

	equity = spend(equity)
	if got := saved(); got != changed+1 {
		t.Fatalf("a figure changed within the minute was saved at once: revision %d, want %d", got, changed+1)
	}
	_, held := store.LastEquityForScope(scope)
	stop()

	core, err := corestore.Open(t.Context(), corestore.Options{Path: db})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	next := riskcapital.NewStore(time.Now, t.Logf)
	if err := next.BindCore(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	if got, at := next.LastEquityForScope(scope); got != equity || at.Before(held) {
		t.Fatalf("the next start reads %v as of %s, want the held reading %v as of %s", got, at, equity, held)
	}
}
