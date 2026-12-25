// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketlines

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// fakeHeldQuotes refuses the first release as held, then accepts it.
type fakeHeldQuotes struct {
	fakeConnector
	releases chan struct{}
	held     bool
}

func (f *fakeHeldQuotes) UnsubscribeForSession(context.Context, broker.SessionBinding, string) error {
	if !f.held {
		f.held = true
		return &broker.ReleaseHeldError{Key: "HK.00001", RetryAfter: 10 * time.Millisecond}
	}
	f.releases <- struct{}{}
	return nil
}

// A release inside the broker's minimum hold is deferred, not lost.
func TestManagerDefersAReleaseInsideTheHold(t *testing.T) {
	quotes := &fakeHeldQuotes{releases: make(chan struct{}, 1)}
	m := New(func() Quotes { return quotes })
	entry := &subEntry{sym: "HK.00001", owner: quotes, binding: fakeSession, taps: map[*frameTap]struct{}{}, stop: make(chan struct{})}
	m.teardown(entry, "HK.00001")
	select {
	case <-quotes.releases:
	case <-time.After(2 * time.Second):
		t.Fatal("the deferred release never ran")
	}
}

// A deferred release waits for the per-symbol init lock so a concurrent
// re-subscribe mid-handshake cannot have its line unsubscribed out from under it.
func TestManagerDeferredReleaseWaitsForPerSymbolInitLock(t *testing.T) {
	quotes := &fakeHeldQuotes{releases: make(chan struct{}, 1)}
	m := New(func() Quotes { return quotes })
	entry := &subEntry{sym: "HK.00001", owner: quotes, binding: fakeSession, taps: map[*frameTap]struct{}{}, stop: make(chan struct{})}

	initLock := m.symInitLock("HK.00001")
	initLock.Lock()
	m.teardown(entry, "HK.00001")
	// Let the 10ms RetryAfter timer expire while a new Subscribe holds initLock
	// before inserting its entry into m.subs.
	time.Sleep(25 * time.Millisecond)
	m.subsMu.Lock()
	m.subs["HK.00001"] = &subEntry{sym: "HK.00001", owner: quotes, binding: fakeSession, taps: map[*frameTap]struct{}{}, stop: make(chan struct{})}
	m.subsMu.Unlock()
	initLock.Unlock()

	select {
	case <-quotes.releases:
		t.Fatal("deferred release unsubscribed an active re-subscribed line")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestDisplayRetiredReleaseCannotDestroyReplacement(t *testing.T) {
	m := New(nil)
	old := &subEntry{sym: "SYNTH", stop: make(chan struct{}), taps: map[*frameTap]struct{}{}}
	newer := &subEntry{sym: "SYNTH", stop: make(chan struct{}), taps: map[*frameTap]struct{}{}, refcount: 1}
	m.subs["SYNTH"] = newer
	m.release("SYNTH", nil, old)
	m.emitEntryError("SYNTH", old, rpc.FrameErrGatewayLost, "old session ended")
	if m.subs["SYNTH"] != newer || newer.refcount != 1 {
		t.Fatal("retired cleanup destroyed replacement")
	}
	select {
	case <-newer.stop:
		t.Fatal("replacement stopped")
	default:
	}
}

type displayTransport struct{ subscribes, cancels int }

func (f *displayTransport) Key(in broker.Instrument) string {
	return ibkr.MarketDataKeyForContract(brokerIBKR.Contract(in))
}

func (f *displayTransport) Current(b broker.SessionBinding) bool { return b == fakeSession }

func (f *displayTransport) SubscribeSymbol(_ context.Context, symbol string, _ []string) (string, broker.SessionBinding, error) {
	f.subscribes++
	return symbol, fakeSession, nil
}

func (f *displayTransport) Subscribe(_ context.Context, in broker.Instrument, _ []string) (string, broker.SessionBinding, error) {
	f.subscribes++
	return f.Key(in), fakeSession, nil
}

func (f *displayTransport) Unsubscribe(context.Context, string) error { f.cancels++; return nil }

func (f *displayTransport) UnsubscribeForSession(ctx context.Context, _ broker.SessionBinding, key string) error {
	return f.Unsubscribe(ctx, key)
}

func (f *displayTransport) Snapshot() map[string]*broker.Quote { return nil }

func (f *displayTransport) Load() (broker.Load, bool) { return broker.Load{}, false }

func TestDisplaySharedRoutedBorrowerCannotCancelFeed(t *testing.T) {
	transport := &displayTransport{}
	m := New(func() Quotes { return transport })
	m.coalesce = time.Hour
	contract := ibkr.Contract{Symbol: "SYNTH", ConID: 101, SecType: "STK", Exchange: "SMART", Currency: "USD"}
	_, leaveStream, err := m.HoldContract(t.Context(), contract)
	if err != nil {
		t.Fatal(err)
	}
	_, leaveSnapshot, err := m.HoldContract(t.Context(), contract)
	if err != nil {
		t.Fatal(err)
	}
	leaveSnapshot(t.Context())
	if transport.subscribes != 1 || transport.cancels != 0 || m.activeCount() != 1 {
		t.Fatal("snapshot destroyed stream subscription")
	}
	leaveStream(t.Context())
	if transport.cancels != 1 || m.activeCount() != 0 {
		t.Fatal("last consumer leaked broker line")
	}
}
