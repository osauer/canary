// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func (s *Server) attachProtectionCoverage(ctx context.Context, res *rpc.PositionsResult, symbolFilter, typeFilter string, portfolioHealth ibkrlib.PortfolioStreamHealth) {
	if res == nil {
		return
	}
	now := time.Now()
	if s != nil {
		now = s.orderNow()
	}
	if s == nil {
		res.ProtectionCoverage = holdings.Protection(res, nil, false, "server unavailable", now)
		return
	}
	views, err := s.loadOrderViewList()
	if err != nil {
		res.ProtectionCoverage = holdings.Protection(res, nil, false, err.Error(), now)
		return
	}
	scope := s.currentBrokerStateScope()
	orders := make([]rpc.OrderView, 0, len(views))
	for _, view := range views {
		if !orderbook.ViewInScope(view, scope) || !holdings.ProtectionOrderShown(view, symbolFilter, typeFilter) {
			continue
		}
		orders = append(orders, view)
	}
	reconcileFlatPositionProtectiveOrders(orders, res, now)
	res.ProtectionCoverage = holdings.Protection(res, orders, true, "", now)
	s.attachStopRestoreReports(ctx, res.ProtectionCoverage, scope)
}
