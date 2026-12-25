// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func currentPortfolioAuthority(a *rpc.AccountDataAuthority) bool {
	return a != nil && a.Availability == rpc.AccountDataAvailable && a.Freshness == rpc.AccountDataFreshnessCurrent && a.Scope.AccountID != "" && a.Scope.AccountMode != ""
}
func (s *Server) handlePortfolioSnapshot(ctx context.Context) (*rpc.PortfolioSnapshotResult, error) {
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return nil, s.gatewayUnavailableError()
	}
	p, err := s.handlePositionsList(ctx, &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		return nil, err
	}
	a, err := s.handleAccountSummary(ctx)
	if err != nil {
		return nil, err
	}
	if !currentPortfolioAuthority(p.Authority) || !currentPortfolioAuthority(a.Authority) || p.Authority.Scope != a.Authority.Scope || a.BaseCurrency == "" || p.Portfolio == nil || p.Portfolio.BaseCurrency != a.BaseCurrency {
		return nil, errors.New("current consistent portfolio scope unavailable")
	}
	classes := holdings.ClassifyUnderlyings(ctx, p, classificationRoute, s.brokerClassificationResolver(c, binding))
	if !c.SessionCurrent(binding) {
		return nil, errors.New("broker session changed during portfolio observation")
	}
	// Account selection is distinct from connector lifetime.
	if !sameBrokerScope(stateio.RecordScope(a.Authority.Scope.Broker, a.Authority.Scope.AccountID, a.Authority.Scope.AccountMode), s.currentBrokerStateScope()) {
		return nil, errors.New("portfolio scope changed")
	}
	return holdings.AllocationTables(a, p, classes), nil
}
