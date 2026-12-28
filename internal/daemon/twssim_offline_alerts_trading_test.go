// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"net"
	"slices"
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
	go func() {
		for {
			if _, err := login.Accept(); err != nil {
				return
			}
		}
	}()
	covered := func() bool {
		snap, rerr := dispatchJSON[rpc.AlertCandidateSnapshot](t, d.srv, rpc.MethodAlertCandidates, struct{}{})
		if rerr != nil {
			t.Fatalf("alerts: %+v", rerr)
		}
		return slices.Contains(snap.Coverage.CoveredSources, rpc.AlertSourceRulebook)
	}
	// The outage itself uncovers it once; the next evaluation, made without a
	// broker, covers it again.
	d.waitFor("the Rulebook to be uncovered by the outage", 60*time.Second, func() bool { return !covered() })
	d.waitFor("the Rulebook to be judged without a broker", 90*time.Second, covered)
	for end := time.Now().Add(65 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		if !covered() {
			t.Fatal("a reconnect attempt took the Rulebook's coverage away")
		}
	}
}
