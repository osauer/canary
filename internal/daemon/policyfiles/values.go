// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func positiveFinite(v float64) bool { return v > 0 && finite(v) }

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func trailOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}
