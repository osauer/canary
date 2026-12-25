// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketlines

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// fakeConnector is the subscription manager's quote seam with one session
// that is always current (fakeSession); the manager's own session handling
// is proven against the fake TWS elsewhere.
type fakeConnector struct {
	mu             sync.Mutex
	cache          map[string]*broker.Quote
	subscribed     map[string]int
	contracts      map[string]broker.Instrument
	unsubscribed   map[string]int
	subscribeError error

	subscribeDelay time.Duration
}

// fakeSession is the one binding a fake seam issues; a zero binding is never
// current by the seam's contract, so fakes issue this one.
var fakeSession = broker.SessionBinding{Kind: broker.KindIBKR, Generation: 1, Epoch: 1}

func newFakeConnector() *fakeConnector {
	return &fakeConnector{
		cache:        map[string]*broker.Quote{},
		subscribed:   map[string]int{},
		contracts:    map[string]broker.Instrument{},
		unsubscribed: map[string]int{},
	}
}

func (f *fakeConnector) Key(in broker.Instrument) string {
	return ibkrlib.MarketDataKeyForContract(brokerIBKR.Contract(in))
}

func (f *fakeConnector) Current(b broker.SessionBinding) bool { return b == fakeSession }

func (f *fakeConnector) SubscribeSymbol(ctx context.Context, symbol string, _ []string) (string, broker.SessionBinding, error) {
	if err := f.awaitSubscription(ctx); err != nil {
		return "", fakeSession, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribed[symbol]++
	return symbol, fakeSession, nil
}

func (f *fakeConnector) Subscribe(ctx context.Context, in broker.Instrument, _ []string) (string, broker.SessionBinding, error) {
	if err := f.awaitSubscription(ctx); err != nil {
		return "", fakeSession, err
	}
	key := f.Key(in)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribed[key]++
	f.contracts[key] = in
	return key, fakeSession, nil
}

func (f *fakeConnector) Load() (broker.Load, bool) { return broker.Load{}, false }

func (f *fakeConnector) awaitSubscription(ctx context.Context) error {
	if f.subscribeError != nil {
		return f.subscribeError
	}
	if f.subscribeDelay <= 0 {
		return nil
	}
	select {
	case <-time.After(f.subscribeDelay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeConnector) Unsubscribe(_ context.Context, symbol string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unsubscribed[symbol]++
	return nil
}

func (f *fakeConnector) UnsubscribeForSession(ctx context.Context, b broker.SessionBinding, symbol string) error {
	if b != fakeSession {
		return nil
	}
	return f.Unsubscribe(ctx, symbol)
}

func (f *fakeConnector) Snapshot() map[string]*broker.Quote {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]*broker.Quote, len(f.cache))
	for k, v := range f.cache {
		copy := *v
		out[k] = &copy
	}
	return out
}

func (f *fakeConnector) putTick(symbol string, bid, ask, last float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cache[symbol] = &broker.Quote{Bid: bid, Ask: ask, Last: last}
}

func (f *fakeConnector) subCount(symbol string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscribed[symbol]
}

type testManager struct {
	*Manager
	gatewayUp *atomic.Bool
}

func newTestManager(fake *fakeConnector) *testManager {
	gatewayUp := &atomic.Bool{}
	gatewayUp.Store(true)
	m := &Manager{
		subs:     map[string]*subEntry{},
		coalesce: 5 * time.Millisecond,
		connector: func() Quotes {
			if !gatewayUp.Load() {
				return nil
			}
			return fake
		},
	}
	return &testManager{Manager: m, gatewayUp: gatewayUp}
}

func TestFanoutSharesIBKRLine(t *testing.T) {
	t.Parallel()
	fake := newFakeConnector()
	m := newTestManager(fake)
	defer m.Close()

	a := subscribeTest(t, m, "AAPL")
	b := subscribeTest(t, m, "AAPL")

	if got := fake.subCount("AAPL"); got != 1 {
		t.Fatalf("SubscribeMarketData called %d times, want 1 (refcount must collapse)", got)
	}
	if got := m.activeCount(); got != 1 {
		t.Fatalf("activeCount: got %d, want 1", got)
	}

	fake.putTick("AAPL", 100.0, 100.05, 100.02)
	fA := receiveFrame(t, a, 200*time.Millisecond)
	fB := receiveFrame(t, b, 200*time.Millisecond)
	if *fA.Bid != *fB.Bid || *fA.Ask != *fB.Ask || *fA.Last != *fB.Last {
		t.Errorf("subscribers got different frames: A=%+v B=%+v", fA, fB)
	}
}

func TestGatewayLostEmitsTerminalFrame(t *testing.T) {
	t.Parallel()
	fake := newFakeConnector()
	m := newTestManager(fake)
	defer m.Close()

	frames := subscribeTest(t, m, "AAPL")

	fake.putTick("AAPL", 100.0, 100.1, 100.05)
	receiveFrame(t, frames, 200*time.Millisecond)

	m.gatewayUp.Store(false)

	terminal := receiveFrame(t, frames, 200*time.Millisecond)
	if terminal.Error == nil {
		t.Fatalf("expected terminal error frame, got %+v", terminal)
	}
	if terminal.Error.Code != rpc.FrameErrGatewayLost {
		t.Errorf("error code: got %q, want %q", terminal.Error.Code, rpc.FrameErrGatewayLost)
	}

	select {
	case _, ok := <-frames:
		if ok {
			t.Errorf("frame channel should be closed after gateway_lost")
		}
	case <-time.After(200 * time.Millisecond):
		t.Errorf("frame channel did not close after gateway_lost")
	}
}

func subscribeTest(t *testing.T, manager *testManager, symbol string) <-chan rpc.Frame {
	t.Helper()
	frames, release, err := manager.Subscribe(context.Background(), symbol)
	if err != nil {
		t.Fatalf("Subscribe %s: %v", symbol, err)
	}
	t.Cleanup(release)
	return frames
}

func receiveFrame(t *testing.T, ch <-chan rpc.Frame, timeout time.Duration) rpc.Frame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatalf("frame channel closed prematurely")
		}
		return f
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for frame after %s", timeout)
		return rpc.Frame{}
	}
}

// activeCount reports the number of distinct symbols currently held by
// the manager. Used by tests; safe to call concurrently.
func (m *Manager) activeCount() int {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	return len(m.subs)
}

// sessionConnector is a quote seam with a session of its own that can end.
type sessionConnector struct {
	*fakeConnector
	session broker.SessionBinding
	lost    atomic.Bool
}

func (c *sessionConnector) Current(b broker.SessionBinding) bool {
	return !c.lost.Load() && b == c.session
}

func (c *sessionConnector) SubscribeSymbol(ctx context.Context, symbol string, ticks []string) (string, broker.SessionBinding, error) {
	key, _, err := c.fakeConnector.SubscribeSymbol(ctx, symbol, ticks)
	return key, c.session, err
}

// An entry is bound to the seam and session its line was opened in, and the
// first subscriber after a rebuild gets an entry bound to the new ones.
func TestEntryIsBoundToTheSessionOfItsLine(t *testing.T) {
	first := &sessionConnector{fakeConnector: newFakeConnector(), session: broker.SessionBinding{Kind: broker.KindIBKR, Generation: 1, Epoch: 1}}
	second := &sessionConnector{fakeConnector: newFakeConnector(), session: broker.SessionBinding{Kind: broker.KindIBKR, Generation: 2, Epoch: 1}}
	var now atomic.Pointer[sessionConnector]
	now.Store(first)
	m := New(func() Quotes { return now.Load() })
	m.coalesce = 5 * time.Millisecond
	t.Cleanup(m.Close)
	bound := func(c, other *sessionConnector) {
		t.Helper()
		m.subsMu.Lock()
		entry := m.subs["SPY"]
		m.subsMu.Unlock()
		if entry == nil || entry.owner != Quotes(c) || !c.Current(entry.binding) || other.Current(entry.binding) {
			t.Fatalf("entry %+v is not bound to its session", entry)
		}
	}

	frames, release, err := m.Subscribe(t.Context(), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	bound(first, second)

	first.lost.Store(true)
	if fr := receiveFrame(t, frames, 2*time.Second); fr.Error == nil || fr.Error.Code != rpc.FrameErrGatewayLost {
		t.Fatalf("after the session loss: %+v, want the gateway_lost frame", fr)
	}
	now.Store(second)
	_, release2, err := m.Subscribe(t.Context(), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	bound(second, first)
}
