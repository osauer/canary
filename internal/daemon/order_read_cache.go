// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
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

// readOrderJournal reads the journal for a check that decides on an order. It
// shares the kept fold; while other writers keep the store's head moving it
// folds the events itself rather than fail.
func (s *Server) readOrderJournal() (orderbook.OrderJournalRead, error) {
	projection, err := s.loadOrderReadProjection()
	if errors.Is(err, orderbook.ErrOrderJournalHeadUnstable) {
		history, err := s.orders.orderJournal.ReadHistory(context.Background())
		if err != nil {
			return orderbook.OrderJournalRead{}, err
		}
		return orderbook.OrderJournalRead{Rows: history.Rows, Views: orderbook.BuildOrderViews(orderbook.JournalEventsOf(history.Rows))}, nil
	}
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
