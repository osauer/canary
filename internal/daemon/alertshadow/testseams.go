// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Seams for tests in other packages. Production code never calls them.

func (c *Composer) SetNowForTest(now func() time.Time) {
	c.now = now
}

// BrokerScopeForTest builds a BrokerScope directly from account and mode strings for tests.
func BrokerScopeForTest(account, mode string) BrokerScope {
	return BrokerScope{account: account, mode: mode}
}

// SourceEvaluationsForTest is how many evaluations of source the registry has
// counted in scope.
func (c *Composer) SourceEvaluationsForTest(scope BrokerScope, source rpc.AlertSource) uint64 {
	durable, _, _ := c.registry.scopeState(scope.authority)
	for _, row := range durable.Metrics.Sources {
		if row.Source == source {
			return row.Measurements.Evaluations
		}
	}
	return 0
}
