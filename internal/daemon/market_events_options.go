// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// marketEventOptions is what the daemon gives a cache once, at construction.
type marketEventOptions struct {
	Now func() time.Time // nil is the wall clock
	// NoIBKRHosts keeps the IBKR borrow-fee FTP dial off under another broker.
	NoIBKRHosts bool
	// Offline keeps every public source off (Nasdaq Trader's Reg SHO list and
	// halts, the borrow-fee FTP) in a simulated daemon; broker reads stay on.
	Offline bool
	// Infof and Warnf report borrow-fee failure-class changes and recovery; nil
	// is silent.
	Infof, Warnf func(string, ...any)
	// StreamHealth and PositionsInScope are the daemon's trust boundary for the
	// streaming portfolio: an alertshadow.OrderIntegrityHealth value for the
	// stream's receipt, and whether every held row belongs to the scope.
	StreamHealth     func(stateio.BrokerScope, ibkrlib.PortfolioStreamHealth, time.Time) string
	PositionsInScope func([]*ibkrlib.RawPosition, stateio.BrokerScope) bool
	Sources          marketEventSources
}

// marketEventSources replaces reads of the outside world in tests. A nil field is the
// production read: Nasdaq Trader, IBKR's FTP hosts, and the connector handed
// to the snapshot.
type marketEventSources struct {
	RegSHO func(ctx context.Context, now time.Time) (marketEventRegSHOEntry, error)
	Halts  func(ctx context.Context) (marketEventHaltsEntry, error)
	// BorrowFees acquires the IBKR short-stock file. lastSourceURL names the
	// endpoint that served the retained last-good file, which is tried first.
	BorrowFees         func(ctx context.Context, lastSourceURL string) (marketEventBorrowFeeEntry, error)
	HistoricalFeeRates func(context.Context, ibkrlib.Contract, int, time.Duration) ([]ibkrlib.HistoricalBar, error)
	Positions          func() ([]*ibkrlib.RawPosition, ibkrlib.PortfolioStreamHealth, error)
	Inventory          func() (borrowInventoryTransport, bool)
}

// marketEventHoldLine borrows the daemon's market-data line of a symbol until release.
type marketEventHoldLine func(ctx context.Context, symbol string) (release func(), err error)

func newMarketEventCache(o marketEventOptions) *marketEventCache {
	c := &marketEventCache{
		noIBKRHosts: o.NoIBKRHosts, offline: o.Offline, infof: o.Infof, warnf: o.Warnf,
		streamHealth: o.StreamHealth, positionsInScope: o.PositionsInScope,
		fetchRegSHO: o.Sources.RegSHO, fetchHalts: o.Sources.Halts, fetchBorrowFees: o.Sources.BorrowFees,
		fetchHistoricalFeeRates: o.Sources.HistoricalFeeRates, readCachedPositions: o.Sources.Positions,
		openInventoryTransport: o.Sources.Inventory,
		regSHOFreshFor:         marketEventsRegSHOFreshFor,
		haltsFreshFor:          marketEventsHaltsFreshFor,
		now:                    o.Now,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.fetchRegSHO == nil {
		c.fetchRegSHO = fetchLatestNasdaqRegSHO
	}
	if c.fetchHalts == nil {
		c.fetchHalts = fetchNasdaqTradeHalts
	}
	if c.fetchBorrowFees == nil {
		c.fetchBorrowFees = ibkrBorrowFeeFTP.fetch
	}
	return c
}
