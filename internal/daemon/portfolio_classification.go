// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// classificationLookupTimeout bounds one name's contract-details read.
const classificationLookupTimeout = 3 * time.Second

// classificationRoute is the contract a holding's classification is asked for.
func classificationRoute(c rpc.ContractParams) (ibkrlib.Contract, error) {
	routed, _, _, err := normaliseStockQuoteContract(c)
	return routed, err
}

// brokerClassificationResolver wraps the connector's contract-details read
// in the session cache.
func (s *Server) brokerClassificationResolver(c *ibkrlib.Connector, binding ibkrlib.ConnectorSessionBinding) holdings.ClassificationResolver {
	return holdings.CachedClassifications(s.marketCaches.classifications, binding, func(ctx context.Context, contract ibkrlib.Contract) (ibkrlib.MarketClassification, error) {
		return c.MarketClassification(ctx, contract, classificationLookupTimeout)
	}, s.warnf)
}
