// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// LendingPosition is a statement-dated loan annotation on an exact stock.
// NetRatePct is the customer rate from matching fee evidence, not an
// indicative borrow rate. OwnedQuantity refers to the same statement date.
type LendingPosition struct {
	AsOf          time.Time `json:"as_of"`
	State         string    `json:"state"`
	Quantity      float64   `json:"quantity"`
	OwnedQuantity *float64  `json:"owned_quantity,omitempty"`
	Currency      string    `json:"currency"`
	NetRatePct    *float64  `json:"net_rate_pct,omitempty"`
	Collateral    *float64  `json:"collateral,omitempty"`
}

// FinancingSummary explains earned fees over exact, exclusive-opening and
// inclusive-closing equity dates. Complete totals are nullable; known sums
// never stand in for a complete range or missing FX evidence.
type FinancingSummary struct {
	SchemaVersion     string                    `json:"schema_version"`
	State             string                    `json:"state"`
	Reason            string                    `json:"reason,omitempty"`
	From              time.Time                 `json:"from"`
	To                time.Time                 `json:"to"`
	AsOf              time.Time                 `json:"as_of,omitzero"`
	BaseCurrency      string                    `json:"base_currency,omitempty"`
	EarnedBase        *float64                  `json:"earned_base,omitempty"`
	KnownEarnedBase   *float64                  `json:"known_earned_base,omitempty"`
	Native            []FinancingCurrencyAmount `json:"native"`
	FeeCount          int                       `json:"fee_count"`
	CoveredDays       int                       `json:"covered_days"`
	ExpectedDays      int                       `json:"expected_days"`
	PNLReconciliation string                    `json:"pnl_reconciliation"`
	PaymentLinkage    string                    `json:"payment_linkage"`
	Fingerprint       string                    `json:"fingerprint"`
}

// FinancingFeesResult carries full-period attribution independently of the
// filtered page. Cursor continuity is bound to scope, period and projection.
type FinancingFeesResult struct {
	Summary       FinancingSummary `json:"summary"`
	Fees          []FinancingFee   `json:"fees"`
	ConID         int64            `json:"con_id,omitempty"`
	FilteredCount int              `json:"filtered_count"`
	NextCursor    string           `json:"next_cursor,omitempty"`
}

// FinancingFeesParams selects a bounded read, optionally restricted to an
// exact contract. From/To are a paired override of the Edge equity boundaries.
type FinancingFeesParams struct {
	Window      string `json:"window,omitempty"`
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	ConID       int64  `json:"con_id,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Cursor      string `json:"cursor,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// FinancingFee is one sanitized earned-fee row; ID is opaque. BaseAmount is
// available only with statement conversion evidence or the same currency.
type FinancingFee struct {
	ID           string    `json:"id"`
	ConID        int64     `json:"con_id"`
	Symbol       string    `json:"symbol"`
	ValueDate    time.Time `json:"value_date"`
	StartDate    time.Time `json:"start_date,omitzero"`
	Currency     string    `json:"currency"`
	Quantity     *float64  `json:"quantity,omitempty"`
	NetFee       *float64  `json:"net_fee,omitempty"`
	NetRatePct   *float64  `json:"net_rate_pct,omitempty"`
	Collateral   *float64  `json:"collateral,omitempty"`
	FXRateToBase *float64  `json:"fx_rate_to_base,omitempty"`
	BaseAmount   *float64  `json:"base_amount,omitempty"`
}

// FinancingCurrencyAmount is the sum of known customer net fees in one
// native currency. Coverage on the enclosing summary qualifies the sum.
type FinancingCurrencyAmount struct {
	Currency string  `json:"currency"`
	Amount   float64 `json:"amount"`
}
