// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Server) loadOrderReadProjection() (*orderbook.OrderReadProjection, error) {
	if s == nil || s.orders.orderJournal == nil {
		return nil, fmt.Errorf("%w: %w", ErrTradingDisabled, errOrderJournalAbsent)
	}
	return s.orders.orderReads.Load(s.orders.orderJournal)
}

// readOrderJournal reads the journal for a check that decides on an order.
func (s *Server) readOrderJournal() (orderbook.OrderJournalRead, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return orderbook.OrderJournalRead{}, err
	}
	return orderbook.OrderJournalRead{Rows: projection.Rows, Views: projection.JournaledViews()}, nil
}

func (s *Server) orderHealthSnapshot() ([]rpc.OrderView, string, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return nil, "", err
	}
	return projection.ViewsAt(s.orderNow()), projection.LastEvent, nil
}
