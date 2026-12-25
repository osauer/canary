// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondfacts"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Bill and bond facts for the console (internal-docs/design/bond-orders.md,
// "Bill and bond facts"): what the daemon hands the part bondfacts, which works
// them out.

// fillBondFacts fills each classified line's Facts. Rows supply the broker's
// mark, market value and unrealised gain; the directory supplies lines and
// cached quotes; the journal supplies purchase lots; the records supply the
// benchmark yield at purchase.
func (s *Server) fillBondFacts(ctx context.Context, bonds []rpc.PositionBond, rows []rpc.PositionView, now time.Time) {
	if s == nil || len(bonds) == 0 {
		return
	}
	byConID := map[int]rpc.PositionView{}
	for _, row := range rows {
		if row.ConID > 0 {
			byConID[row.ConID] = row
		}
	}
	dir := s.bondDirectory()
	records := s.bondYieldRecords()
	views, events := s.bondFactsOrderViews()
	scope := s.currentBrokerStateScope()
	in := bondfacts.Input{Dir: dir, Records: records, Views: views, Events: events, Scope: scope, Held: bonds, PolicyISINs: s.bondFactsPolicyISINs(), Now: now}
	for i := range bonds {
		b := &bonds[i]
		if b.Class != rpc.BondClassBill && b.Class != rpc.BondClassBond {
			continue
		}
		b.Facts = bondfacts.For(ctx, in, b, byConID[b.ConID])
	}
	records.Save(ctx, s.coreStore, now)
}

// bondFactsOrderViews loads the journal's order views once per read; a
// journal that cannot be read leaves purchases to the broker's cost.
func (s *Server) bondFactsOrderViews() ([]rpc.OrderView, orderbook.OrderEventRows) {
	if s.orders.orderJournal == nil {
		return nil, nil
	}
	views, events, err := s.loadOrderViews()
	if err != nil {
		return nil, nil
	}
	return views, events
}

// bondFactsPolicyISINs are the EUR bills the sweep policy names, the
// benchmark candidates beyond the held book.
func (s *Server) bondFactsPolicyISINs() []string {
	if s.policies.protectionPolicies == nil {
		return nil
	}
	policy, _ := s.policies.protectionPolicies.Active()
	bucket := policy.Cash.Sweep
	if bucket == nil {
		return nil
	}
	return slices.Clone(bucket.ForCurrency("EUR").ISINs)
}

// bondfacts.YieldRecords returns the server's records, loading them from daemon.db
// on first use.
func (s *Server) bondYieldRecords() *bondfacts.YieldRecords {
	b := s.bondSupport()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.yields == nil {
		b.yields = &bondfacts.YieldRecords{}
	}
	b.yields.Load(s.coreStore)
	return b.yields
}
