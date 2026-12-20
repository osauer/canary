// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// OrderBondTerms is a BOND order's instrument conventions and its line's
// order grid, carried on the draft so the signed preview says what one unit
// and one price point mean. A cash_sweep row's terms come from the proposal
// engine (internal-docs/design/cash-sweep.md); a bond named by identifier
// gets its terms and issuer evidence from the daemon
// (internal-docs/design/bond-orders.md). The preview reads the grid from the
// line's contract details.
type OrderBondTerms struct {
	ResolutionSource string `json:"resolution_source,omitempty"`
	// Exact maturity and identity reviewed in the proposal, rechecked at preview.
	Maturity        string  `json:"maturity,omitempty"`
	MaturitySource  string  `json:"maturity_source,omitempty"`
	CUSIP           string  `json:"cusip,omitempty"`
	ISIN            string  `json:"isin,omitempty"`
	Instrument      string  `json:"instrument"`
	QuantityUnit    string  `json:"quantity_unit"`
	FacePerUnit     float64 `json:"face_per_unit"`
	PriceConvention string  `json:"price_convention"`
	MinTick         float64 `json:"min_tick,omitempty"`
	MinSize         float64 `json:"min_size,omitempty"`
	SizeIncrement   float64 `json:"size_increment,omitempty"`
	// FaceValue is quantity × FacePerUnit, in the contract's currency.
	FaceValue float64 `json:"face_value,omitempty"`
	// TradingCapExemptUpToBase is set only by the daemon, for a cash_sweep
	// row whose policy writes bills_exempt_from_trading_max_notional = true:
	// the bill order may pass the order cap in force ([order_limits]) up to
	// this base notional (the sweep's order cap in force), never beyond.
	// Zero exempts nothing.
	TradingCapExemptUpToBase float64 `json:"trading_cap_exempt_up_to_base,omitempty"`
	// The issuer evidence a buy named by identifier was admitted by: the
	// class (BondIssuer*), the issuer, the source and when it was read or
	// published, and the annual coupon in percent. Empty on a cash_sweep row
	// and on a sale.
	IssuerClass    string    `json:"issuer_class,omitempty"`
	Issuer         string    `json:"issuer,omitempty"`
	EvidenceSource string    `json:"evidence_source,omitempty"`
	EvidenceAsOf   time.Time `json:"evidence_as_of,omitzero"`
	Coupon         *float64  `json:"coupon,omitempty"`
	// AccruedBound bounds the accrued interest a buy pays on top of its
	// price: one year of coupon on the face, in the contract's currency. The
	// order's value for the order cap includes it.
	AccruedBound float64 `json:"accrued_bound,omitempty"`
	// A buy's rate risk at its limit price (bond-orders.md, phase 1): yield to
	// maturity in percent, modified duration in years, and the loss in the
	// contract's currency on a one-point rise in yields. Nil when the bond
	// cannot be measured (a sweep bill carries no coupon here).
	YieldPct         *float64 `json:"yield_pct,omitempty"`
	ModifiedDuration *float64 `json:"modified_duration,omitempty"`
	RateShockLoss    *float64 `json:"rate_shock_loss,omitempty"`
}
