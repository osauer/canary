// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !trading

package daemon

import "context"

// protectiveStopGuardWrite is unreachable without the trading write
// capability: runProtectiveStopGuard returns before planning.
func (s *Server) protectiveStopGuardWrite(context.Context, protectiveStopGuardStep) error {
	return ErrTradingDisabled
}

// withdrawUnprotectedEntries has nothing to withdraw without the trading
// write capability: no protected add was ever sent.
func (s *Server) withdrawUnprotectedEntries(context.Context) {}

// runStopRestores has nothing to put back without the trading write
// capability: no stop was changed for a sale, and none can be sent.
func (s *Server) runStopRestores(context.Context) {}

// settleStopRestores is runStopRestores for a caller that already writes.
func (s *Server) settleStopRestores(context.Context) map[int]string { return nil }
