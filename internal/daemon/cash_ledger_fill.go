// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// cashLedgerFillCutoff bounds cash receipts by the latest locally confirmed
// fill. It certifies neither settlement nor complete account-wide activity:
// offline and unobserved other-client executions remain outside this journal.
// An absent journal is unknown, including in a build without trading support.
func (s *Server) cashLedgerFillCutoff(scope stateio.BrokerScope) (time.Time, error) {
	if !brokerScopeConcrete(scope) {
		return time.Time{}, cashplan.ErrFillsUnknown
	}
	if s == nil {
		return time.Time{}, fmt.Errorf("%w: %w: %w", cashplan.ErrFillsUnknown, ErrTradingDisabled, errOrderJournalAbsent)
	}
	failures := s.orders.orderLifecyclePersistenceFailures.Load()
	if s.orders.orderLifecyclePersistenceUncertain.Load() {
		return time.Time{}, cashplan.ErrFillsUnknown
	}
	views, events, err := s.loadOrderViews()
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %w", cashplan.ErrFillsUnknown, err)
	}
	cutoff, err := cashplan.FillCutoff(views, events, scope, s.orderNow())
	if s.orders.orderLifecyclePersistenceUncertain.Load() || s.orders.orderLifecyclePersistenceFailures.Load() != failures {
		return time.Time{}, cashplan.ErrFillsUnknown
	}
	return cutoff, err
}
