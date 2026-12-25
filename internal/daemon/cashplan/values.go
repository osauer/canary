// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func positiveFinite(v float64) bool { return v > 0 && finite(v) }

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}

func derefFloat(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// money is a whole amount and its currency, without separators.
func money(value float64, currency string) string {
	if currency = strings.TrimSpace(currency); currency == "" {
		return fmt.Sprintf("%.0f", value)
	}
	return fmt.Sprintf("%.0f %s", value, currency)
}

func appendBlockerOnce(blockers []rpc.TradingBlocker, next rpc.TradingBlocker) []rpc.TradingBlocker {
	if slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == next.Code }) {
		return blockers
	}
	return append(blockers, next)
}

func viewInScope(view rpc.OrderView, scope stateio.BrokerScope) bool {
	return scope.AccountMatches(view.Account) && stateio.BrokerScopedModeMatches(view.Mode, scope.Mode)
}
