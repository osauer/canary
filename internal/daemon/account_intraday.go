// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/accountday"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// accountIntradayEvery is how often the loop looks for an empty bucket.
const accountIntradayEvery = 30 * time.Second

// accountIntradaySample admits one account read as a sample for sess, or
// refuses it. Every guard fails toward a gap.
func accountIntradaySample(sess marketcal.Session, scope stateio.BrokerScope, snap accountSnapshot) (rpc.AccountIntradayPoint, string, bool) {
	raw := snap.raw
	if raw == nil || snap.provenance != broker.ProvenanceRequest || snap.observedAt.IsZero() ||
		!sameBrokerScope(snap.source.scope, scope) || raw.NetLiquidation == nil || !accountday.UsableValue(*raw.NetLiquidation) ||
		!raw.BaseCurrencyProvenance.Proven() || strings.TrimSpace(raw.BaseCurrency) == "" ||
		!accountday.Trading(sess, snap.observedAt) {
		return rpc.AccountIntradayPoint{}, "", false
	}
	return rpc.AccountIntradayPoint{At: snap.observedAt.UTC(), Value: *raw.NetLiquidation}, strings.ToUpper(strings.TrimSpace(raw.BaseCurrency)), true
}

func (s *Server) runAccountIntradayLoop(ctx context.Context) {
	ticker := time.NewTicker(accountIntradayEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sampleAccountIntraday(ctx)
		}
	}
}

// sampleAccountIntraday reads the account once per empty bucket of an open
// session. The read is the shared single-flight account snapshot, so another
// reader's fresh read serves it without a second broker request.
func (s *Server) sampleAccountIntraday(ctx context.Context) {
	now := s.nowUTC()
	sess, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, now)
	if err != nil || !accountday.Trading(sess, now) || !s.accounts.accountIntraday.Bound() {
		return
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return
	}
	key := accountday.SourceKey(accountday.ScopeSource(scope))
	if s.accounts.accountIntraday.HasBucket(key, sess, accountday.BucketIndex(sess.Open, now)) {
		return
	}
	connector := s.gatewayConnector()
	if connector == nil {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	snap, err := s.readAccountSnapshot(readCtx, s.adapterFor(connector))
	cancel()
	if err != nil {
		return
	}
	point, currency, ok := accountIntradaySample(sess, scope, snap)
	if !ok {
		return
	}
	if _, err := s.accounts.accountIntraday.Record(ctx, key, sess, currency, point, s.nowUTC()); err != nil {
		s.logger.Warnf("Account intraday sample for session %s failed: %v", sess.Date, err)
	}
}

func (s *Server) handleAccountIntraday(_ context.Context, req *rpc.Request) (*rpc.AccountIntradayResult, error) {
	if err := rpc.ValidateAccountIntradayParams(req.Params); err != nil {
		return nil, errBadRequest(err.Error())
	}
	now := s.nowUTC()
	out := &rpc.AccountIntradayResult{Kind: rpc.AccountIntradayKind, AsOf: now, Status: rpc.AccountIntradayAvailable, Sessions: []rpc.AccountIntradaySession{}}
	if sess, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, now); err == nil && sess.State != marketcal.StateUnknown {
		out.MarketSession = &rpc.AccountIntradayMarketSession{Date: sess.Date, State: string(sess.State), IsOpen: accountday.Trading(sess, now), Open: sess.Open.UTC(), Close: sess.Close.UTC()}
	}
	scope := s.currentBrokerStateScope()
	switch {
	case !brokerScopeConcrete(scope):
		out.Status, out.Reason = rpc.AccountIntradayUnavailable, "No broker account is resolved, so no account history can be attributed."
		return out, nil
	case !s.accounts.accountIntraday.Bound():
		out.Status, out.Reason = rpc.AccountIntradayUnavailable, "The daemon's state store is not available."
		return out, nil
	}
	out.Sessions = accountday.Rows(s.accounts.accountIntraday.SessionsFor(accountday.SourceKey(accountday.ScopeSource(scope))))
	return out, nil
}
