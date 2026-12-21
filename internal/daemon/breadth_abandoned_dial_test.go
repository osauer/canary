// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/discover"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// When this Mac lost IPv4 and TWS its link to IBKR, a bulk-lane dial took
// longer than breadthClientStartBudget; the flow gave up and called Stop,
// which does nothing before Start has returned, so the dial carried on,
// seated a session on client id 16 that nothing owned, and every later dial
// was refused with 326 until the daemon restarted (264 times in five hours).
// A dial the flow gives up on must leave no session at the gateway, and the
// next dial must seat the lane.
func TestBreadthDialPastItsBudgetLeavesNoSessionBehind(t *testing.T) {
	budget := breadthClientStartBudget
	breadthClientStartBudget = 300 * time.Millisecond
	t.Cleanup(func() { breadthClientStartBudget = budget })

	sim := twssim.Start(t, twssim.Options{})
	const hold = time.Second // inside the connection's 5 s startup read
	sim.HoldStartup(hold)

	out := &lockedBuffer{}
	s := newTestServer(t)
	s.logger = NewLogger(out, "debug")
	ep := discover.Endpoint{Host: "127.0.0.1", Port: sim.Port(), ClientID: 15, Account: twssim.DefaultAccount, PortOrigin: discover.OriginPinned}
	s.endpoint = ep
	t.Cleanup(s.stopBreadthConnector)

	dial := func() {
		s.mu.Lock()
		s.breadthLane.breadthConnectInFlight = true
		s.mu.Unlock()
		s.breadthConnectFlow(t.Context(), ep)
	}

	dial()
	if !strings.Contains(out.String(), "handshake timeout") {
		t.Fatalf("the held dial did not run out its budget:\n%s", out.String())
	}
	s.mu.Lock()
	seated := s.breadthLane.breadthConnector
	s.mu.Unlock()
	if seated != nil {
		t.Fatal("a dial past its budget seated the lane")
	}

	// Past the hold an abandoned dial would have started its session; the
	// gateway must hold none.
	sim.HoldStartup(0)
	deadline := time.Now().Add(hold + 2*time.Second)
	for sim.Sessions() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the dial the flow gave up on still holds %d session(s) at the gateway", sim.Sessions())
		}
		time.Sleep(10 * time.Millisecond)
	}

	dial()
	s.mu.Lock()
	lane := s.breadthLane.breadthConnector
	s.mu.Unlock()
	if lane == nil || !lane.IsReady() {
		t.Fatalf("the next dial did not seat the lane:\n%s", out.String())
	}
	if n := sim.Sessions(); n != 1 {
		t.Fatalf("gateway sessions = %d, want the seated lane's one", n)
	}
}
