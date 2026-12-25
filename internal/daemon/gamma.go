// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// installGamma builds the zero-gamma service; Start attaches daemon.db to it.
func (s *Server) installGamma() {
	s.gamma = gammazero.New(s.gammaDeps())
}

// gammaDeps binds the zero-gamma service to this daemon.
func (s *Server) gammaDeps() gammazero.Deps {
	return gammazero.Deps{
		Now:       s.gatewayLogClock,
		Connector: s.gammaConnector,
		HoldUnderlying: func(ctx context.Context, symbol string) (func(), error) {
			return s.marketCaches.subs.Hold(ctx, symbol)
		},
		PrevClose: func(symbol string, now time.Time) float64 {
			if s.marketCaches.prevCloses != nil {
				if entry, ok := s.marketCaches.prevCloses.Get(symbol, now); ok && entry.Value > 0 {
					return entry.Value
				}
			}
			return 0
		},
		OutageOwns: s.logGatewayDependency,
		Published:  s.handleGammaPublication,
		Infof:      s.infof,
		Warnf:      s.warnf,
		Debugf:     s.debugf,
	}
}

// gammaConnector returns the connector a scheduled compute runs on. Without
// one it says why nothing is computed: under the open gateway outage, or as
// its own warning when no outage accounts for it.
func (s *Server) gammaConnector(caller string) *ibkrlib.Connector {
	c := s.gatewayConnector()
	if c == nil && !s.logGatewayDependency("gamma gateway connector unavailable, skipping compute") {
		s.logger.Warnf("gamma %s: gateway connector unavailable, skipping compute", caller)
	}
	return c
}

// handleGammaZeroSPX serves gamma.zero_spx.
func (s *Server) handleGammaZeroSPX(ctx context.Context, req *rpc.Request) (*rpc.GammaZeroSPXResult, error) {
	var p rpc.GammaZeroSPXParams
	if err := decodeFor(api.GammaZeroSPX, req.Params, &p); err != nil {
		return nil, err
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	return s.gamma.Read(ctx, c, p)
}
