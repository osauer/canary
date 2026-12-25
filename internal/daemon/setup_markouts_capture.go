// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	// setupMarkoutQuoteBudget is the read budget. The read starts this long
	// before the target so the accepted quote is at or before the target.
	setupMarkoutQuoteBudget = 5 * time.Second

	// setupMarkoutMaxReads bounds concurrent market-data lines; a target that
	// cannot get a line before its clock is recorded missing.
	setupMarkoutMaxReads = 4
)

var errSetupMarkoutBrokerUnavailable = errors.New("broker session unavailable")

// setupMarkoutBrokerAuthority pins the current connector session without the
// reconnect side effect of order preview: a markout read never steers the
// gateway lifecycle.
func (s *Server) setupMarkoutBrokerAuthority() (*orderPreviewBrokerAuthority, error) {
	s.mu.Lock()
	connector, epoch := s.connector, s.connectorEpoch
	s.mu.Unlock()
	if connector == nil || !connector.IsReady() {
		return nil, errSetupMarkoutBrokerUnavailable
	}
	session, ok := connector.CaptureSession()
	if !ok {
		return nil, errSetupMarkoutBrokerUnavailable
	}
	authority := &orderPreviewBrokerAuthority{connector: connector, connectorEpoch: epoch, session: session}
	if !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return nil, errSetupMarkoutBrokerUnavailable
	}
	return authority, nil
}

// readSetupMarkoutQuote reads the exact contract through the same
// request-owned exact-session read used for option-exit evidence, waiting for
// both sides and their displayed sizes within budget.
func (s *Server) readSetupMarkoutQuote(ctx context.Context, contract rpc.ContractParams, budget time.Duration) (setuprecord.MarkoutQuote, error) {
	if rt := s.setups.setupMarkouts; rt != nil && rt.quote != nil {
		return rt.quote(ctx, contract, budget)
	}
	authority, err := s.setupMarkoutBrokerAuthority()
	if err != nil {
		return setuprecord.MarkoutQuote{}, err
	}
	snap, sizes, err := s.exactSessionContractQuote(ctx, authority, contract, budget, true, true)
	if err != nil {
		if !s.orderPreviewBrokerAuthorityCurrent(authority) {
			return setuprecord.MarkoutQuote{}, errSetupMarkoutBrokerUnavailable
		}
		return setuprecord.MarkoutQuote{}, err
	}
	out := setuprecord.MarkoutQuote{Bid: snap.Bid, Ask: snap.Ask, DataType: snap.DataType, AsOf: snap.PriceAt}
	if sizes.Bid != nil {
		out.BidSize = new(float64(*sizes.Bid))
	}
	if sizes.Ask != nil {
		out.AskSize = new(float64(*sizes.Ask))
	}
	return out, nil
}

// captureDueSetupMarkouts starts one bounded read per exact contract and
// target clock whose capture window [target-budget, target] is open. Reads run
// off the worker loop; a target without a free line stays pending and is
// recorded missing once its clock passes.
func (s *Server) captureDueSetupMarkouts(ctx context.Context, now time.Time) {
	rt := s.setups.setupMarkouts
	if rt == nil {
		return
	}
	groups := map[string][]rpc.SetupMarkoutTarget{}
	for _, t := range rt.store.Pending() {
		if now.Before(t.TargetAt.Add(-setupMarkoutQuoteBudget)) || now.After(t.TargetAt) || rt.isInFlight(t) {
			continue
		}
		key := fmt.Sprintf("%d\x00%d", t.Contract.ConID, t.TargetAt.UnixNano())
		groups[key] = append(groups[key], t)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(a, b) })
	for _, key := range keys {
		group := groups[key]
		select {
		case rt.reads <- struct{}{}:
		default:
			return
		}
		rt.setInFlight(group, true)
		rt.wg.Go(func() {
			defer func() { <-rt.reads }()
			defer rt.setInFlight(group, false)
			s.captureSetupMarkoutGroup(ctx, group)
		})
	}
}

func (s *Server) captureSetupMarkoutGroup(ctx context.Context, group []rpc.SetupMarkoutTarget) {
	if len(group) == 0 {
		return
	}
	started := s.setupMarkoutNow()
	readCtx, cancel := context.WithTimeout(ctx, setupMarkoutQuoteBudget)
	q, err := s.readSetupMarkoutQuote(readCtx, group[0].Contract, setupMarkoutQuoteBudget)
	cancel()
	now := s.setupMarkoutNow()
	q.ReadStartedAt, q.ReadAt = started, now
	resolved := make([]rpc.SetupMarkoutTarget, 0, len(group))
	for _, t := range group {
		if err != nil {
			reason := "quote_unavailable"
			if errors.Is(err, errSetupMarkoutBrokerUnavailable) {
				reason = "broker_unavailable"
			}
			t.ReadStartedAt, t.ReadAt = started.UTC(), now.UTC()
			resolved = append(resolved, setuprecord.MissingMarkout(t, reason, now))
			continue
		}
		resolved = append(resolved, setuprecord.ResolveMarkout(t, q, now))
	}
	if err := s.setups.setupMarkouts.store.Resolve(ctx, resolved); err != nil {
		s.warnf("setup markout capture: %v", err)
	}
}

func (rt *setupMarkoutRuntime) setInFlight(group []rpc.SetupMarkoutTarget, on bool) {
	rt.inFlightMu.Lock()
	defer rt.inFlightMu.Unlock()
	for _, t := range group {
		if on {
			rt.inFlight[setuprecord.MarkoutKey(t)] = true
		} else {
			delete(rt.inFlight, setuprecord.MarkoutKey(t))
		}
	}
}
