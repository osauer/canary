// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// repairCurrencyLedgerFXRatesCached is the Server-scoped variant of
// holdings.RepairLedger: same suspicious-rate policy, but resolution
// consults the last-known-good cache. Before this cache, one transient FX
// snapshot failure zeroed the rate and stripped every *_base field from
// that single response — flipping SPA money formats between consecutive
// SSE snapshots and churning the positions fingerprint. A cached rate
// fresher than fxrates.FreshWindow short-circuits the quote entirely.
func (s *Server) repairCurrencyLedgerFXRatesCached(ctx context.Context, c *ibkrlib.Connector, ledger map[string]broker.CurrencyLedger, baseCcy string) map[string]broker.CurrencyLedger {
	if s == nil || s.marketCaches.fxRates == nil {
		return holdings.RepairLedger(ctx, c, ledger, baseCcy)
	}
	s.marketCaches.fxRates.Harvest(ledger, baseCcy)
	return holdings.RepairLedgerWith(ctx, ledger, baseCcy, holdings.RepairQuoteBudget, s.cachedFXResolver(c))
}

// portfolioFootingFXRate gives the portfolio completeness check a real rate. It
// reads the store only: the check runs under the portfolio locks on the broker
// read loop, and a five percent tolerance outlasts 72 hours of G10 drift.
func (s *Server) portfolioFootingFXRate(baseCcy, ccy string) (float64, bool) {
	rate, _, ok := s.marketCaches.fxRates.Get(baseCcy, ccy, fxrates.TTL)
	return rate, ok
}

func (s *Server) cachedFXResolver(c *ibkrlib.Connector) holdings.RateResolver {
	return func(ctx context.Context, baseCcy, ccy string, timeout time.Duration) (float64, bool) {
		if rate, _, ok := s.marketCaches.fxRates.Get(baseCcy, ccy, fxrates.FreshWindow); ok {
			return rate, true
		}
		if rate, ok := holdings.BasePerCurrency(ctx, c, baseCcy, ccy, timeout); ok && rate > 0 {
			s.marketCaches.fxRates.Put(baseCcy, ccy, rate)
			if s.marketCaches.fxRates.MarkDegraded(baseCcy, ccy, false) && s.logger != nil {
				s.logger.Infof("fx rate %s: live resolution recovered", fxrates.PairKey(baseCcy, ccy))
			}
			return rate, true
		}
		// Concurrent readers resolve the same pair; when a sibling's live
		// quote landed while this attempt was failing, the pair is not
		// degraded — serve the fresh entry and leave the degraded mark alone.
		// (Without this check every parallel brief read logged "live
		// resolution failed; serving last-known-good (age 4s)" and flipped
		// the mark, so the next success logged a recovery that never was.)
		if rate, _, ok := s.marketCaches.fxRates.Get(baseCcy, ccy, fxrates.FreshWindow); ok {
			return rate, true
		}
		rate, age, ok := s.marketCaches.fxRates.Get(baseCcy, ccy, fxrates.TTL)
		if !ok {
			return 0, false
		}
		if s.marketCaches.fxRates.MarkDegraded(baseCcy, ccy, true) && s.logger != nil {
			s.logger.Warnf("fx rate %s: live resolution failed; serving last-known-good %.6f (age %s)", fxrates.PairKey(baseCcy, ccy), rate, age.Round(time.Second))
		}
		return rate, true
	}
}
