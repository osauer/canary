// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// MarketValuePct is a row's size as a percentage of net liquidation, nil where
// either is unknown.
func MarketValuePct(row rpc.PositionView, pos *rpc.PositionsResult) *float64 {
	if row.MarketValueBase == nil || pos == nil || pos.Portfolio == nil || pos.Portfolio.NetLiquidationBase == nil || *pos.Portfolio.NetLiquidationBase <= 0 {
		return nil
	}
	v := math.Abs(*row.MarketValueBase) / *pos.Portfolio.NetLiquidationBase * 100
	return &v
}

// BaseCurrency is the account's base currency as the positions report it, or
// nothing when they do not.
func BaseCurrency(pos *rpc.PositionsResult) string {
	if pos != nil && pos.Portfolio != nil {
		return strings.ToUpper(strings.TrimSpace(pos.Portfolio.BaseCurrency))
	}
	return ""
}
