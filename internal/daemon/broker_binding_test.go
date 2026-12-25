// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A neutral binding names one connector generation and one session epoch
// of it. After a session loss the binding is no longer current on its own
// adapter, and after the daemon rebuilds the connector the new adapter,
// whose epoch counter starts again at 1, does not accept it either: the
// generation differs. The daemon runs its connections without the client's
// auto-reconnect (server.go newConnector), so a lost session is always
// followed by a rebuild; the lost-session case covers the same adapter and
// the rebuild case the repeated epoch.
func TestBrokerBindingIsNotCurrentAcrossSessionLossAndRebuild(t *testing.T) {
	f := startFakeTWS(t)
	s, _ := sessionLossServer(t, f, "2026-10-07T18:00:00Z")
	first := ibkrAdapterReads(s)
	if first == nil || !first.Wraps(s.gatewayConnectorForTest()) {
		t.Fatal("no adapter over the seated connector")
	}
	b, ok := first.Capture()
	if !ok || b.IsZero() || b.Kind != broker.KindIBKR || b.Epoch != 1 {
		t.Fatalf("captured %+v %v", b, ok)
	}
	if again := s.brokerReads(); again != first {
		t.Fatal("a second read built a second adapter over the same connector")
	}
	if !first.Current(b) {
		t.Fatal("the binding is not current on the session that issued it")
	}

	f.drop()
	waitSessionLost(t, s.gatewayConnectorForTest())
	if first.Current(b) {
		t.Fatal("binding current after the session was lost")
	}
	if _, ok := first.Capture(); ok {
		t.Fatal("a lost session was captured")
	}

	reconnectForTest(t, s)
	second := ibkrAdapterReads(s)
	if second == nil || second == first || !second.Wraps(s.gatewayConnectorForTest()) {
		t.Fatal("the rebuilt connector has no adapter of its own")
	}
	if second.Generation() <= first.Generation() {
		t.Fatalf("generation did not advance: %d then %d", first.Generation(), second.Generation())
	}
	b2, ok := second.Capture()
	if !ok || b2.Epoch != 1 || b2.Generation != second.Generation() {
		t.Fatalf("new session captured as %+v %v", b2, ok)
	}
	if b2 == b {
		t.Fatal("a binding of the rebuilt connector equals one of the old")
	}
	if second.Current(b) {
		t.Fatal("the new adapter accepts the old generation's binding with the repeated epoch")
	}
	if first.Current(b2) {
		t.Fatal("the old adapter accepts the new generation's binding")
	}
	if !second.Current(b2) {
		t.Fatal("the new binding is not current on its own adapter")
	}
	if _, err := second.Resolve(t.Context(), b, broker.Instrument{Symbol: "SPY", SecType: "STK", Currency: "USD"}, time.Second); err == nil {
		t.Fatal("resolve with a stale binding succeeded")
	}
}

// The subscription manager's line follows the seam's binding: a session
// loss ends the stream with the gateway_lost frame as before, and the next
// subscriber after the rebuild opens a fresh line on the new adapter rather
// than reusing the entry of the old one (today's resubscribe behaviour,
// now decided by Current on the neutral binding). Each session quotes its own
// price, so the price on the new stream says which session feeds it.
func TestSubscriptionLineFollowsTheSessionAcrossARebuild(t *testing.T) {
	f := startFakeTWS(t)
	f.quoteSession = true
	s, _ := sessionLossServer(t, f, "2026-10-07T18:00:00Z")
	t.Cleanup(s.marketCaches.subs.Close)
	lost := int(f.accepted.Load())

	frames, release, err := s.marketCaches.subs.Subscribe(t.Context(), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if len(s.marketCaches.subs.HeldKeys()) != 1 {
		t.Fatal("no line held")
	}
	requireSessionPrice(t, frames, lost)

	f.drop()
	waitSessionLost(t, s.gatewayConnectorForTest())
	// The stream ends with the gateway_lost frame. Quote frames sent before
	// it (the line's first, coalesced snapshot can land late on a loaded
	// machine) are not the terminal frame and are read past.
	deadline := time.After(5 * time.Second)
terminal:
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatal("the stream closed without the gateway_lost frame")
			}
			if fr.Error == nil {
				continue
			}
			if fr.Error.Code != rpc.FrameErrGatewayLost {
				t.Fatalf("after the session loss: %+v, want the gateway_lost frame", fr)
			}
			break terminal
		case <-deadline:
			t.Fatal("no terminal frame after the session loss")
		}
	}
	if len(s.marketCaches.subs.HeldKeys()) != 0 {
		t.Fatal("the lost line is still held")
	}

	reconnectForTest(t, s)
	rebuilt := int(f.accepted.Load())
	if rebuilt == lost {
		t.Fatal("the rebuild opened no session")
	}
	frames2, release2, err := s.marketCaches.subs.Subscribe(t.Context(), "SPY")
	if err != nil {
		t.Fatalf("subscribe after the rebuild: %v", err)
	}
	defer release2()
	if len(s.marketCaches.subs.HeldKeys()) != 1 {
		t.Fatal("no line held after the rebuild")
	}
	requireSessionPrice(t, frames2, rebuilt)
}

// requireSessionPrice waits for the stream's first price and requires it to
// be the one the fake TWS quotes in session.
func requireSessionPrice(t *testing.T, frames <-chan rpc.Frame, session int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fr, ok := <-frames:
			switch {
			case !ok || fr.Error != nil:
				t.Fatalf("the stream ended before a price of session %d: %+v open %v", session, fr, ok)
			case fr.Last == nil:
				continue
			case *fr.Last != sessionPrice(session):
				t.Fatalf("the stream shows %v, want %v from session %d", *fr.Last, sessionPrice(session), session)
			}
			return
		case <-deadline:
			t.Fatalf("no price of session %d reached the stream", session)
		}
	}
}

// ibkrAdapterReads is the seam accessor's IBKR adapter, nil exactly when the
// accessor is.
func ibkrAdapterReads(s *Server) *brokerIBKR.Adapter {
	a, _ := s.brokerReads().(*brokerIBKR.Adapter)
	return a
}
