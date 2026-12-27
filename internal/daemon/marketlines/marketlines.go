// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketlines

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// coalesceInterval is the cadence at which the per-symbol tick loop
// reads the IBKR market-data cache and (on change) emits a frame to its
// taps. Matches the value used by the pre-fan-out implementation; chosen
// to amortize render churn without lagging visibly behind the gateway.
const coalesceInterval = 150 * time.Millisecond

// GenericTicks is the generic-tick list the daemon requests on every
// symbol subscription. Picked to cover the fields the CLI / MCP consumers
// expect to render: 100 = option volume, 101 = option open interest,
// 104 = historical volatility, 106 = option implied volatility (averaged
// across the chain — the "IV of the underlying" retail platforms display),
// 165 = Misc Stats (delivers 13w/26w/52w highs/lows as tickPrice msgs
// with tick types 15-20), and 236 = shortable shares. 106 and 165 enrich
// the technical and monitor reads; 236 is evidence for the
// market-event borrow-inventory flag.
func GenericTicks() []string { return []string{"100", "101", "104", "106", "165", "236"} }

// Quotes is how the manager reads the broker: broker.Quotes, the read seam's
// quote surface (the IBKR adapter in production, a fake in unit tests, as
// the project's "no mocks for daemon-internal data, but transport seams are
// fair game" rule allows). A subscribe returns the line's key and the
// session binding it was opened in; the entry keeps that binding and the
// manager rechecks it with Current on every tick and at teardown.
type Quotes interface {
	broker.Quotes
	Current(broker.SessionBinding) bool
}

// snapshotOf is one line's cached quote, read alone where the broker can: a
// full snapshot copies every held line.
func snapshotOf(c Quotes, key string) (*broker.Quote, bool) {
	if single, ok := c.(interface {
		SnapshotSymbol(string) (*broker.Quote, bool)
	}); ok {
		md, ok := single.SnapshotSymbol(key)
		return md, ok && md != nil
	}
	md := c.Snapshot()[key]
	return md, md != nil
}

type subscribeFunc func(context.Context, Quotes) (string, broker.SessionBinding, error)

// Manager owns the daemon's per-symbol market-data subscriptions and
// fans tick frames out to multiple consumers (quote.subscribe streams, such
// as the app's live quotes, plus concurrent snapshot holds). At most one IBKR
// market-data line is held per symbol regardless of consumer count; the line
// is released the moment the last consumer goes away.
//
// Locking:
//   - subsMu guards the `subs` map only — held briefly for lookup/insert/
//     delete operations.
//   - Per-symbol init locks (initLocks, guarded by initMu) serialise the
//     IBKR Subscribe/Unsubscribe call for each symbol. Two cold-Subscribes
//     for different symbols proceed in parallel; two cold-Subscribes for
//     the same symbol serialise (only the first does the IBKR call).
//   - Per-entry locks (subEntry.mu) guard refcount, taps, and the cached
//     change-detection state. Tick fan-out and refcount changes for symbol
//     A do not block any operation on symbol B.
type Manager struct {
	subsMu   sync.Mutex
	subs     map[string]*subEntry
	coalesce time.Duration

	initMu    sync.Mutex
	initLocks map[string]*sync.Mutex

	// connector is re-fetched on every tick so a daemon-side reconnect
	// (brokerReads returning the read seam over a fresh connector) is
	// observed without having to thread the new pointer through every active
	// subscription. A nil return, or a seam that no longer reports the
	// entry's session current, means the gateway line is gone and tick loops
	// translate that into a terminal gateway_lost frame.
	connector func() Quotes
}

type subEntry struct {
	sym   string
	owner Quotes
	// binding is the session the line was opened in; the entry is current
	// while owner still reports it so.
	binding  broker.SessionBinding
	stopOnce sync.Once
	stop     chan struct{}

	// mu guards everything below. Per-symbol scope so fan-out and
	// release on one symbol don't block operations on another.
	mu       sync.Mutex
	refcount int
	taps     map[*frameTap]struct{}

	// Cached last-emitted state for change-detection.
	lastBid, lastAsk, lastLast float64
	lastBidSize, lastAskSize   int
	lastDataType               string
	emitted                    bool
}

type frameTap struct {
	ch chan rpc.Frame
}

// New is a manager that reads the broker through what connector returns at each
// use; nil while there is no session.
func New(connector func() Quotes) *Manager {
	return &Manager{
		subs:      map[string]*subEntry{},
		coalesce:  coalesceInterval,
		initLocks: map[string]*sync.Mutex{},
		connector: connector,
	}
}

// symInitLock returns (creating on demand) the per-symbol init mutex.
// Callers hold it for the duration of an IBKR SubscribeMarketData /
// UnsubscribeMarketData call so the IBKR-side state for that symbol is
// serialised, without blocking operations on other symbols.
func (m *Manager) symInitLock(sym string) *sync.Mutex {
	m.initMu.Lock()
	defer m.initMu.Unlock()
	if m.initLocks == nil {
		m.initLocks = map[string]*sync.Mutex{}
	}
	if lock, ok := m.initLocks[sym]; ok {
		return lock
	}
	lock := &sync.Mutex{}
	m.initLocks[sym] = lock
	return lock
}

// acquire is the shared body of Subscribe, SubscribeContract, Hold and
// HoldContract. addTap=true attaches a frame channel; addTap=false (the
// holds) keeps the IBKR line open without receiving frames.
//
// ctx bounds the underlying pkg/ibkr subscribe call. Per-request
// callers (RPC handlers serving a deadline) should pass their request ctx
// so a saturated slot pool honours the deadline; long-lived background
// holders may pass context.Background(). Subsequent references to the
// same symbol skip the IBKR-side subscribe (refcount bump only), so ctx
// is effectively a no-op past the first call.
func (m *Manager) acquire(ctx context.Context, sym string, addTap bool, subscribe subscribeFunc) (*frameTap, string, *subEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := m.connector()
	if c == nil {
		return nil, "", nil, ibkrlib.ErrIBKRUnavailable
	}
	initLock := m.symInitLock(sym)
	initLock.Lock()
	locked := true
	defer func() {
		if locked {
			initLock.Unlock()
		}
	}()

	m.subsMu.Lock()
	e, exists := m.subs[sym]
	m.subsMu.Unlock()
	if exists && !entryCurrent(e, c) {
		m.subsMu.Lock()
		delete(m.subs, sym)
		m.subsMu.Unlock()
		m.teardown(e, sym)
		exists = false
	}
	subKey := sym

	if !exists {
		// First reference for this symbol — open the IBKR line outside
		// any cross-symbol lock. pkg/ibkr's SubscribeMarketData is itself
		// idempotent, so a duplicate call from a stale prior session
		// resolves without surfacing an error here.
		key, binding, err := subscribe(ctx, c)
		if !c.Current(binding) {
			// The session that opened the line is gone (or none was
			// captured): the line, if any, belongs to nobody.
			return nil, "", nil, ibkrlib.ErrIBKRUnavailable
		}
		if err != nil {
			return nil, "", nil, fmt.Errorf("subscribe %s: %w", sym, err)
		}
		if strings.TrimSpace(key) != "" {
			subKey = key
		}
		if subKey != sym {
			initLock.Unlock()
			locked = false
			initLock = m.symInitLock(subKey)
			initLock.Lock()
			locked = true
			m.subsMu.Lock()
			e, exists = m.subs[subKey]
			m.subsMu.Unlock()
		}
		if exists && !entryCurrent(e, c) {
			m.subsMu.Lock()
			delete(m.subs, subKey)
			m.subsMu.Unlock()
			m.teardown(e, subKey)
			exists = false
		}
		if !exists {
			e = &subEntry{
				sym:     subKey,
				owner:   c,
				binding: binding,
				taps:    map[*frameTap]struct{}{},
				stop:    make(chan struct{}),
			}
			m.subsMu.Lock()
			m.subs[subKey] = e
			m.subsMu.Unlock()
			go m.tickLoop(e)
		}
	}

	var tap *frameTap
	if addTap {
		tap = &frameTap{ch: make(chan rpc.Frame, 16)}
	}
	e.mu.Lock()
	if tap != nil {
		e.taps[tap] = struct{}{}
	}
	e.refcount++
	seedExisting := tap != nil && e.emitted
	e.mu.Unlock()
	if seedExisting {
		if md, ok := snapshotOf(c, subKey); ok {
			frame := buildFrame(md, ibkrpoll.DataTypeName(md.FeedType))
			select {
			case tap.ch <- frame:
			default:
			}
		}
	}
	return tap, subKey, e, nil
}

// Subscribe acquires a market-data reference for sym and returns a frame
// channel that delivers coalesced ticks until release is called or a
// terminal error frame arrives. release is always safe to call exactly
// once (typically via defer).
//
// When this is the first reference to sym, an IBKR market-data line is
// opened and the per-symbol tick loop spins up. Subsequent Subscribe
// callers attach a new tap onto the existing fan-out.
//
// ctx bounds the cold-path slot-acquire on first reference; see acquire.
func (m *Manager) Subscribe(ctx context.Context, sym string) (<-chan rpc.Frame, func(), error) {
	sym = strings.ToUpper(strings.TrimSpace(sym))
	if sym == "" {
		return nil, func() {}, errors.New("subscribe: symbol required")
	}
	tap, key, entry, err := m.acquire(ctx, sym, true, func(subCtx context.Context, c Quotes) (string, broker.SessionBinding, error) {
		return c.SubscribeSymbol(subCtx, sym, GenericTicks())
	})
	if err != nil {
		return nil, func() {}, err
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		m.release(key, tap, entry)
	}
	return tap.ch, release, nil
}

// SubscribeContract streams an exact instrument. Callers hand over the IBKR
// contract they already hold; the manager maps it onto the seam's identity
// at this boundary, so the broker-neutral manager keeps one caller contract.
func (m *Manager) SubscribeContract(ctx context.Context, contract ibkrlib.Contract) (<-chan rpc.Frame, func(), error) {
	key := ibkrlib.MarketDataKeyForContract(contract)
	if key == "" {
		return nil, func() {}, errors.New("subscribe: contract symbol required")
	}
	in := brokerIBKR.Instrument(contract)
	tap, actualKey, entry, err := m.acquire(ctx, key, true, func(subCtx context.Context, c Quotes) (string, broker.SessionBinding, error) {
		return c.Subscribe(subCtx, in, GenericTicks())
	})
	if err != nil {
		return nil, func() {}, err
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		m.release(actualKey, tap, entry)
	}
	return tap.ch, release, nil
}

// Hold acquires a market-data reference without subscribing to the frame
// fan-out. Used by the snapshot path: it wants the IBKR line to stay open
// while it polls the cached tick state via Connector.MarketDataSnapshot(), but
// it doesn't consume per-tick frames.
//
// ctx bounds the cold-path slot-acquire; see acquire.
func (m *Manager) Hold(ctx context.Context, sym string) (func(), error) {
	sym = strings.ToUpper(strings.TrimSpace(sym))
	if sym == "" {
		return func() {}, errors.New("hold: symbol required")
	}
	_, key, entry, err := m.acquire(ctx, sym, false, func(subCtx context.Context, c Quotes) (string, broker.SessionBinding, error) {
		return c.SubscribeSymbol(subCtx, sym, GenericTicks())
	})
	if err != nil {
		return func() {}, err
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		m.release(key, nil, entry)
	}, nil
}

// release drops a reference. If tap is non-nil it is also removed from the
// fan-out and its channel closed. On the last reference, the IBKR line is
// unsubscribed and the tick loop stopped.
func (m *Manager) release(sym string, tap *frameTap, expected *subEntry) {
	m.releaseContext(context.Background(), sym, tap, expected)
}
func (m *Manager) releaseContext(ctx context.Context, sym string, tap *frameTap, expected *subEntry) {
	initLock := m.symInitLock(sym)
	initLock.Lock()
	defer initLock.Unlock()

	m.subsMu.Lock()
	e, ok := m.subs[sym]
	m.subsMu.Unlock()
	if !ok || e != expected {
		return
	}

	e.mu.Lock()
	if tap != nil {
		if _, present := e.taps[tap]; present {
			delete(e.taps, tap)
			// Closing the tap's channel signals the consumer's range
			// loop to exit. Safe because the tick loop also takes e.mu
			// before sending, so no concurrent send can race the close.
			close(tap.ch)
		}
	}
	e.refcount--
	teardown := e.refcount <= 0
	e.mu.Unlock()

	if teardown {
		m.subsMu.Lock()
		delete(m.subs, sym)
		m.subsMu.Unlock()
		m.teardownContext(ctx, e, sym)
	}
}

func entryCurrent(e *subEntry, c Quotes) bool {
	return e.owner == c && c.Current(e.binding)
}

// teardown stops the tick loop and unsubscribes the IBKR line. The IBKR
// call happens under the per-symbol init lock (held by the caller) so a
// concurrent Subscribe for the same symbol waits for unsubscribe to
// complete before issuing a fresh subscribe.
func (m *Manager) teardown(e *subEntry, sym string) {
	m.teardownContext(context.Background(), e, sym)
}

func (m *Manager) teardownContext(ctx context.Context, e *subEntry, sym string) {
	e.stopOnce.Do(func() {
		close(e.stop)
		e.mu.Lock()
		for tap := range e.taps {
			close(tap.ch)
			delete(e.taps, tap)
		}
		e.mu.Unlock()
		// The line is released only in the session that opened it; a
		// line of a lost session is gone with it.
		if c := e.owner; c != nil && c.Current(e.binding) {
			cleanup, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			err := c.UnsubscribeForSession(cleanup, e.binding, sym)
			if held, ok := errors.AsType[*broker.ReleaseHeldError](err); ok {
				m.deferRelease(c, e.binding, sym, held.RetryAfter)
			}
		}
	})
}

// deferRelease releases a line after its minimum hold, unless the session ended or
// a new reference took the line back. A retry that is itself refused waits again.
func (m *Manager) deferRelease(c Quotes, binding broker.SessionBinding, sym string, after time.Duration) {
	time.AfterFunc(after, func() {
		initLock := m.symInitLock(sym)
		initLock.Lock()
		defer initLock.Unlock()
		m.subsMu.Lock()
		_, active := m.subs[sym]
		m.subsMu.Unlock()
		if active || !c.Current(binding) {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := c.UnsubscribeForSession(cleanup, binding, sym)
		if held, ok := errors.AsType[*broker.ReleaseHeldError](err); ok {
			m.deferRelease(c, binding, sym, held.RetryAfter)
		}
	})
}

// tickLoop reads the IBKR market-data cache on the coalesce cadence and
// fans out a Frame to every tap whenever a tick field, the size, or the
// data-type-notice changes. Exits when sub.stop is closed.
//
// Gateway-loss detection is the connector() returning nil mid-stream: in
// that case the loop emits a terminal gateway_lost frame to every tap,
// closes them, and returns.
func (m *Manager) tickLoop(e *subEntry) {
	coalesce := m.coalesce
	if coalesce <= 0 {
		coalesce = coalesceInterval
	}
	t := time.NewTicker(coalesce)
	defer t.Stop()

	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
			c := m.connector()
			if c == nil || !entryCurrent(e, c) {
				m.emitEntryError(e.sym, e, rpc.FrameErrGatewayLost,
					"IB Gateway connection dropped during streaming subscription")
				return
			}
			e.mu.Lock()
			noReaders := len(e.taps) == 0
			e.mu.Unlock()
			if noReaders {
				continue
			}
			md, ok := snapshotOf(c, e.sym)
			if !ok {
				continue
			}
			dt := ibkrpoll.DataTypeName(md.FeedType)

			e.mu.Lock()
			if e.emitted &&
				md.Bid == e.lastBid && md.Ask == e.lastAsk && md.Last == e.lastLast &&
				md.BidSize == e.lastBidSize && md.AskSize == e.lastAskSize &&
				dt == e.lastDataType {
				e.mu.Unlock()
				continue
			}
			frame := buildFrame(md, dt)
			for tap := range e.taps {
				select {
				case tap.ch <- frame:
				default:
					// Backpressure: tap is full (consumer not draining
					// fast enough). Drop this frame for that tap; the
					// next change-tick will retry. Honest > stalling.
				}
			}
			e.lastBid, e.lastAsk, e.lastLast = md.Bid, md.Ask, md.Last
			e.lastBidSize, e.lastAskSize = md.BidSize, md.AskSize
			e.lastDataType = dt
			e.emitted = true
			e.mu.Unlock()
		}
	}
}

// emitError sends a terminal error frame to every tap on sym, closes the
// tap channels, removes the entry, and unsubscribes the IBKR line. Idempotent
// against double-call: a second invocation against an already-torn-down sym
// is a no-op.
func (m *Manager) emitError(sym string, code, message string) {
	m.emitEntryError(sym, nil, code, message)
}
func (m *Manager) emitEntryError(sym string, expected *subEntry, code, message string) {
	initLock := m.symInitLock(sym)
	initLock.Lock()
	defer initLock.Unlock()

	frame := rpc.Frame{
		T:     time.Now(),
		Error: &rpc.FrameError{Code: code, Message: message},
	}
	m.subsMu.Lock()
	e, ok := m.subs[sym]
	if ok && expected != nil && e != expected {
		m.subsMu.Unlock()
		return
	}
	if ok {
		delete(m.subs, sym)
	}
	m.subsMu.Unlock()
	if !ok {
		return
	}

	e.mu.Lock()
	for tap := range e.taps {
		select {
		case tap.ch <- frame:
		default:
			// Consumer hasn't drained the buffer — fall back to closing
			// without the explicit frame. The closed channel still signals
			// "stream over"; the consumer just won't see the structured
			// reason. Better than blocking the teardown.
		}
		close(tap.ch)
	}
	e.taps = map[*frameTap]struct{}{}
	e.mu.Unlock()
	m.teardown(e, sym)
}

// Close emits a daemon_shutdown frame to every active subscription and
// tears them down. Called from Server.Stop so MCP clients and CLI watchers
// see a structured terminal frame instead of an opaque socket close.
func (m *Manager) Close() {
	m.subsMu.Lock()
	syms := make([]string, 0, len(m.subs))
	for sym := range m.subs {
		syms = append(syms, sym)
	}
	m.subsMu.Unlock()
	for _, sym := range syms {
		m.emitError(sym, rpc.FrameErrDaemonShutdown, "canary daemon shutting down")
	}
}

// HeldKeys lists the keys of the lines the manager holds now, the keys the
// broker's quote cache files them under.
func (m *Manager) HeldKeys() []string {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	out := make([]string, 0, len(m.subs))
	for key := range m.subs {
		out = append(out, key)
	}
	return out
}

// buildFrame projects a cached quote into the wire frame shape, using nil
// pointers for fields the broker hasn't delivered yet. Note: the original
// code lifted on `!= 0` for all fields, but bid/ask/last only carry positive
// prices and negative values would be a protocol bug, so broker.Positive is the
// safer semantic.
func buildFrame(md *broker.Quote, dt string) rpc.Frame {
	if dt == "" && (md.Last > 0 || md.Bid > 0 || md.Ask > 0) {
		dt = rpc.MarketDataUnknown
	}
	return rpc.Frame{
		T:        time.Now(),
		DataType: dt,
		Bid:      broker.Positive(md.Bid),
		Ask:      broker.Positive(md.Ask),
		Last:     broker.Positive(md.Last),
		BidSize:  broker.Positive(md.BidSize),
		AskSize:  broker.Positive(md.AskSize),
	}
}

// HoldContract retains a shared routed line without a polling frame tap.
func (m *Manager) HoldContract(ctx context.Context, contract ibkrlib.Contract) (string, func(context.Context), error) {
	key := ibkrlib.MarketDataKeyForContract(contract)
	if key == "" {
		return "", func(context.Context) {}, errors.New("contract symbol required")
	}
	in := brokerIBKR.Instrument(contract)
	_, actual, entry, err := m.acquire(ctx, key, false, func(ctx context.Context, c Quotes) (string, broker.SessionBinding, error) {
		return c.Subscribe(ctx, in, GenericTicks())
	})
	if err != nil {
		return "", func(context.Context) {}, err
	}
	var once sync.Once
	return actual, func(ctx context.Context) { once.Do(func() { m.releaseContext(ctx, actual, nil, entry) }) }, nil
}
