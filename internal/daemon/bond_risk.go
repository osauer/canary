// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondfacts"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Bond risk of the held book (internal-docs/design/bond-orders.md, phase 1).
// Each classified bill or bond is measured at its mark: the issuer evidence
// a buy is admitted by (bond_evidence.go) supplies issuer, class, coupon and
// maturity; risk.MeasureBond derives yield, duration and the loss on a
// one-point rise; the book sums them in the account base. Measurement only:
// nothing here warns, blocks or changes a verdict.

// measureBondPositions fills each bond row's risk fields and returns the
// book, nil when none is held. Evidence is read through the sources' caches
// within bondPositionWait; a line still waiting says so and is measured on a
// later read.
func (s *Server) measureBondPositions(ctx context.Context, bonds []rpc.PositionBond, stocks []rpc.PositionView, nlvBase *float64, baseCcy string, now time.Time) *risk.BondBook {
	if len(bonds) == 0 {
		return nil
	}
	rows := map[int]rpc.PositionView{}
	for _, row := range stocks {
		if row.ConID > 0 {
			rows[row.ConID] = row
		}
	}
	src := s.bondEvidenceSupport()
	evCtx, cancel := context.WithTimeout(ctx, bondPositionWait)
	defer cancel()
	lines := make([]risk.BondBookLine, 0, len(bonds))
	for i := range bonds {
		b := &bonds[i]
		row, ok := rows[b.ConID]
		if ok && row.MarketValueBase != nil {
			b.MarketValueBase = new(*row.MarketValueBase)
		}
		bondfacts.Measure(evCtx, src, b, now)
		lines = append(lines, risk.BondBookLine{Symbol: b.Symbol, Currency: b.Currency, Issuer: nonEmptyString(b.EvidenceIssuer, b.Issuer),
			IssuerClass: b.IssuerClass, MarketValueBase: b.MarketValueBase, RateShockLossBase: b.RateShockLossBase, Unmeasured: b.RiskUnmeasured})
	}
	// The console's per-line facts (bond_facts.go) read the measured rows.
	s.fillBondFacts(ctx, bonds, stocks, now)
	return risk.SummarizeBondBook(lines, nlvBase, baseCcy)
}
