// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// TWS restarts overnight and then waits at its login: its port accepts a
// connection and never answers. Through one reconnect attempt after another the
// Rulebook's alerts keep one state. They once read as uncovered and covered in
// turn, and every turn stored the whole alert record.
func TestSimulatedTWSAlertsHoldStillWhileTWSWaitsForLogin(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	d.bookEvidence()
	addr := d.sim.Addr()
	d.sim.Close()
	var login net.Listener
	d.waitFor("the port to be free", 10*time.Second, func() bool {
		var err error
		login, err = net.Listen("tcp", addr)
		return err == nil
	})
	defer login.Close()
	var attempts atomic.Int64
	go func() {
		for {
			if _, err := login.Accept(); err != nil {
				return
			}
			attempts.Add(1)
		}
	}()
	covered := func() bool {
		snap, rerr := dispatchJSON[rpc.AlertCandidateSnapshot](t, d.srv, rpc.MethodAlertCandidates, struct{}{})
		if rerr != nil {
			t.Fatalf("alerts: %+v", rerr)
		}
		return slices.Contains(snap.Coverage.CoveredSources, rpc.AlertSourceRulebook)
	}
	// The hold starts at the first evaluation made without a broker, which a
	// client's read asks for as the daemon's own minute does. Whether the
	// source reads as uncovered before it is chance: only a heartbeat that
	// falls between the outage and this evaluation shows it.
	d.waitFor("the Rulebook to be judged without a broker", 90*time.Second, func() bool {
		if d.srv.currentRulebookBinding().brokerCaptured {
			return false
		}
		if _, rerr := dispatchJSON[rpc.RulesResult](t, d.srv, rpc.MethodRulesSnapshot, rpc.RulesSnapshotParams{}); rerr != nil {
			t.Fatalf("rules: %+v", rerr)
		}
		binding := d.srv.currentRulebookBinding()
		_, judged := d.srv.cachedRulebookResult(binding, rulesPreviewTTL, d.srv.orderNow().UTC())
		return judged && !binding.brokerCaptured
	})
	before := attempts.Load()
	for end := time.Now().Add(2*alertShadowObservationEvery + 5*time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		if !covered() {
			t.Fatal("a reconnect attempt took the Rulebook's coverage away")
		}
	}
	if n := attempts.Load() - before; n < 2 {
		t.Fatalf("%d reconnect attempts while the coverage was watched, want several", n)
	}
}
