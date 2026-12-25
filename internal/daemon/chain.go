// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"

	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// chains is what a chain read takes from the daemon.
func (s *Server) chains() optionchain.Source {
	src := optionchain.Source{
		Connector:   func() *ibkrlib.Connector { return s.gatewayConnector() },
		Unavailable: s.gatewayUnavailableError,
		Quote: func(ctx context.Context, p rpc.QuoteSnapshotParams) (*rpc.Quote, error) {
			raw, err := json.Marshal(p)
			if err != nil {
				return nil, err
			}
			return s.handleQuoteSnapshot(ctx, &rpc.Request{ID: "chain-spot-fallback", Method: rpc.MethodQuoteSnapshot, Params: raw})
		},
		Clock: s.gatewayLogClock,
		IVs:   s.marketCaches.expiryIVs,
		Infof: s.infof,
		Warnf: s.warnf,
	}
	if s.marketCaches.subs != nil {
		src.Hold = s.marketCaches.subs.Hold
	}
	return src
}

func (s *Server) handleChainExpiries(ctx context.Context, req *rpc.Request) (*rpc.ChainExpiriesResult, error) {
	var p rpc.ChainExpiriesParams
	if err := decodeFor(api.ChainExpiries, req.Params, &p); err != nil {
		return nil, err
	}
	return s.chains().Expiries(ctx, p)
}

func (s *Server) handleChainFetch(ctx context.Context, req *rpc.Request) (*rpc.ChainResult, error) {
	var p rpc.ChainFetchParams
	if err := decodeFor(api.ChainFetch, req.Params, &p); err != nil {
		return nil, err
	}
	return s.chains().Fetch(ctx, p)
}
