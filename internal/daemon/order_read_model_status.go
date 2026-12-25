// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"
)

func (s *Server) orderNow() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

//lint:ignore U1000 used by the trading-tag order placement path
func (s *Server) reservedBrokerOrderIDFloor() (int, error) {
	if s == nil || s.orders.orderJournal == nil {
		return 0, nil
	}
	store, err := s.orders.orderJournal.CoreStore()
	if err != nil {
		return 0, err
	}
	floor, err := store.GlobalOrderIDFloor(context.Background())
	return int(floor), err
}
