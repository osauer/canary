// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/rpc"
)

// probeWSHEntitlement is the earnings cache's account check on the optional
// WSH feed: WSH only with the subscription, and not tried while it is
// absent.
func (s *Server) probeWSHEntitlement(ctx context.Context) earnings.SecondaryAccess {
	if s == nil {
		return earnings.SecondaryUnknown
	}
	conn := s.gatewayConnector()
	if conn == nil {
		return earnings.SecondaryUnknown
	}
	return earnings.ProbeWSHAccess(ctx, conn)
}

// fetchEarningsIdentity is an exact contract-details read, deliberately
// independent from WSH metadata/event entitlement and provider backoff.
func (s *Server) fetchEarningsIdentity(ctx context.Context, sym string, conID int) (earnings.IdentityFetchResult, error) {
	now := time.Now().UTC()
	if s != nil && s.now != nil {
		now = s.now().UTC()
	}
	if s == nil {
		return earnings.IdentityFailure(rpc.SourceFailureGatewayUnavailable, now), earnings.ErrIdentityRequestFailed
	}
	return earnings.FetchWSHIdentity(ctx, sym, conID, now, s.gatewayConnector())
}

// fetchWSHEarningsProvider is the approved secondary-provider hook for the
// earnings cache. It deliberately projects raw broker JSON and errors into a
// small typed result before either can reach persistence or RPC.
func (s *Server) fetchWSHEarningsProvider(ctx context.Context, sym string) (earnings.ProviderFetchResult, error) {
	now := time.Now().UTC()
	if s != nil && s.now != nil {
		now = s.now().UTC()
	}
	if s == nil {
		return earnings.TransportFailureResult(rpc.SourceFailureGatewayUnavailable, rpc.SourceFailureStageWSHMetadata, true, now), earnings.ErrWSHGatewayUnavailable
	}
	return earnings.FetchWSH(ctx, sym, now, s.gatewayConnector(), s.infof)
}
