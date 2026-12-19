// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

// OrderFXTerms are the daemon-internal terms a currency_leveling row's
// CASH/IDEALPRO preview carries (OrderPreviewParams.FX): the borrowed
// currency, its trade-date cash and target, the funding currency and its
// free cash, and the slippage bound. A CASH preview without them is refused,
// so no RPC caller can preview a conversion.
type OrderFXTerms struct {
	Currency        string  `json:"currency"`
	FundingCurrency string  `json:"funding_currency"`
	Cash            float64 `json:"cash"`
	Target          float64 `json:"target"`
	FundingCash     float64 `json:"funding_cash"`
	MaxSlippageBP   float64 `json:"max_slippage_bp"`
	// Bid and Ask are the live quote the preview bounded the limit from.
	Bid *float64 `json:"bid,omitempty"`
	Ask *float64 `json:"ask,omitempty"`
}
