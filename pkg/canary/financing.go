// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// LendingPosition is a statement-dated managed-stock-loan annotation.
type LendingPosition = canaryrpc.LendingPosition

// FinancingSummary is missing-aware earned-fee attribution for an exact period.
type FinancingSummary = canaryrpc.FinancingSummary

// FinancingCurrencyAmount is known earned income in one native currency.
type FinancingCurrencyAmount = canaryrpc.FinancingCurrencyAmount

// FinancingFee is one sanitized net earned fee, with optional conversion evidence.
type FinancingFee = canaryrpc.FinancingFee

// FinancingFeesParams selects a bounded canary_lending_fees read.
type FinancingFeesParams = canaryrpc.FinancingFeesParams

// FinancingFeesResult contains full-period totals and a separate filtered page.
type FinancingFeesResult = canaryrpc.FinancingFeesResult

// ValidateFinancingFeesResult validates the public lending fee contract.
func ValidateFinancingFeesResult(result FinancingFeesResult) error {
	return rpc.ValidateFinancingFeesResult(result)
}
