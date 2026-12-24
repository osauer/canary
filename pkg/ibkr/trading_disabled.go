// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !trading

package ibkr

import "errors"

// ErrTradingDisabled is returned by unrestricted order-writing methods in the
// default build before an order frame is sent. Building with the "trading" tag
// enables those raw methods. The narrower paper-gated methods remain available
// in either build and write only to a login the broker lists as paper (see
// [PaperOrderGate]); neither build mode nor that check grants application-level
// submit authority.
var ErrTradingDisabled = errors.New("trading disabled (pkg/ibkr is read-only by default; rebuild with -tags trading to enable order wire methods)")

var tradingEnabled = false
