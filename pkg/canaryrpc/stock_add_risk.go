// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

// StockAddMargin is the exact candidate's broker-simulated headroom in base currency.
type StockAddMargin struct {
	Quantity              int      `json:"quantity"`
	ExcessLiquidityBase   float64  `json:"excess_liquidity_base"`
	LookAheadExcessBase   *float64 `json:"look_ahead_excess_base,omitempty"`
	InitialMarginBase     float64  `json:"initial_margin_base"`
	MaintenanceMarginBase float64  `json:"maintenance_margin_base"`
}

// StockAddBlocker is an owning-layer explanation of unavailable capacity.
type StockAddBlocker struct {
	Kind    string `json:"kind"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StockAddPlan is the common equity sizing result. It grants no order authority.
type StockAddPlan struct {
	MaximumKnown        bool                `json:"maximum_known"`
	OrderUpperBound     int                 `json:"order_upper_bound"`
	AllocationRoom      float64             `json:"allocation_room"`
	SupportedQuantity   int                 `json:"supported_quantity,omitempty"`
	RequestedQuantity   int                 `json:"requested_quantity,omitempty"`
	Sizing              string              `json:"sizing"`
	Allowances          []StockAddAllowance `json:"allowances,omitempty"`
	RiskChecks          []StockAddRiskCheck `json:"risk_checks,omitempty"`
	Cash                *StockAddCash       `json:"cash,omitempty"`
	Protection          *StockAddProtection `json:"protection,omitempty"`
	Margin              *StockAddMargin     `json:"margin,omitempty"`
	StockPctBefore      float64             `json:"stock_pct_before"`
	StockPctAfter       float64             `json:"stock_pct_after"`
	UnderlyingPctBefore float64             `json:"underlying_pct_before"`
	UnderlyingPctAfter  float64             `json:"underlying_pct_after"`
	MaxQuantity         int                 `json:"max_quantity"`
	Quantity            int                 `json:"quantity"`
	Before              float64             `json:"before"`
	After               float64             `json:"after"`
	Effect              string              `json:"effect"`
	Cost                float64             `json:"cost"`
	CashAfter           float64             `json:"cash_after_reserves"`
	Binding             string              `json:"binding"`
	Warnings            []StockAddBlocker   `json:"warnings,omitempty"`
	Blockers            []StockAddBlocker   `json:"blockers"`
}

// StockAddAllowance exposes an independent limit in account base currency.
type StockAddAllowance struct {
	Code      string  `json:"code"`
	Limit     float64 `json:"limit"`
	Used      float64 `json:"used"`
	Remaining float64 `json:"remaining"`
	Shares    float64 `json:"shares"`
}

// StockAddRiskCheck explains the same admission measurement before and after an order.
type StockAddRiskCheck struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	BeforeStatus   string `json:"before_status"`
	BeforeEvidence string `json:"before_evidence"`
	AfterStatus    string `json:"after_status,omitempty"`
	AfterEvidence  string `json:"after_evidence,omitempty"`
}

// StockAddCash explains native funding and the account reserve without pooling currencies.
type StockAddCash struct {
	Available               float64 `json:"available"`
	Committed               float64 `json:"committed"`
	CurrencyFloat           float64 `json:"currency_float"`
	ReserveInCurrency       float64 `json:"reserve_in_currency"`
	AccountReserveBase      float64 `json:"account_reserve_base"`
	OtherReserveFundingBase float64 `json:"other_reserve_funding_base"`
	Spendable               float64 `json:"spendable"`
	// BorrowAllowed marks a stated purchase that may borrow its own currency
	// against the account's other cash (buy_stock_on_borrowed_currency):
	// Spendable then includes that borrowing. Borrowed is the debit the
	// exact purchase creates in Currency, which its warning names.
	BorrowAllowed   bool    `json:"borrow_allowed,omitempty"`
	Currency        string  `json:"currency,omitempty"`
	Borrowed        float64 `json:"borrowed,omitempty"`
	BorrowSpendable float64 `json:"-"`
}

// StockAddProtection counts working stop instructions, never guaranteed loss protection.
type StockAddProtection struct {
	StopQuantity    float64 `json:"stop_quantity"`
	UncoveredBefore float64 `json:"uncovered_before"`
	UncoveredAfter  float64 `json:"uncovered_after"`
	PendingQuantity float64 `json:"pending_quantity"`
}
