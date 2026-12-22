// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// AccountDataScope names one concrete broker account and its paper/live mode.
// An aggregate managedAccounts inventory and the literal "All" are not valid
// account IDs and must never be published here as a selected account.
type AccountDataScope struct {
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker      string `json:"broker,omitempty"`
	AccountID   string `json:"account_id"`
	AccountMode string `json:"account_mode"`
}

// SurfaceRevisionFrame carries one coalesced surface-invalidation frame from
// revisions.subscribe. It carries revision counters and names of changed
// surfaces only, never payload data or execution authority.
type SurfaceRevisionFrame struct {
	Version    int               `json:"version"`
	Generation string            `json:"generation"`
	Sequence   uint64            `json:"sequence"`
	Scope      AccountDataScope  `json:"scope,omitzero"`
	Surfaces   map[string]uint64 `json:"surfaces"`
	Changed    []string          `json:"changed,omitempty"`
	EmittedAt  time.Time         `json:"emitted_at"`
}

// MarketTapeParams bounds the completed US equity sessions shown.
type MarketTapeParams struct {
	Sessions int    `json:"sessions,omitempty"`
	History  bool   `json:"history,omitempty"`
	Before   string `json:"before,omitempty"`
}

// AddMarketParams identifies an underlying and optionally an exact selected call.
type AddMarketParams struct {
	Underlying ContractParams `json:"underlying"`
	// Right picks the side: C, the default, for calls; P for protective
	// puts. Selected and Refresh carry the same right.
	Right    string             `json:"right,omitempty"`
	Selected *ContractParams    `json:"selected,omitempty"`
	Refresh  []AddCallSelection `json:"refresh,omitempty"`
	Discover bool               `json:"discover,omitempty"`
	// Ladder asks for the listed strikes nearest Around in one expiry, each
	// with its live quote, so the owner can pick another strike than the
	// suggestion. It is read alone, never beside discovery or refreshes.
	Ladder *AddLadderRequest `json:"ladder,omitempty"`
}

// AddLadderRequest names the expiry whose strikes Add lists and the strike
// they centre on (the row's own pick).
type AddLadderRequest struct {
	Expiry string  `json:"expiry"`
	Around float64 `json:"around"`
}

// AddCallSelection refreshes one previously resolved horizon without re-ranking.
type AddCallSelection struct {
	Horizon  int            `json:"horizon_days"`
	Contract ContractParams `json:"contract"`
}

// AddSearchParams carries the text the owner typed: 1-32 characters of
// letters, digits, dot, space or hyphen.
type AddSearchParams struct {
	Pattern string `json:"pattern"`
}

// AddCallPlanParams contains exact intended terms and the owner's debit ceiling.
type AddCallPlanParams struct {
	RoundSize  bool           `json:"round_size,omitempty"`
	Contract   ContractParams `json:"contract"`
	LimitPrice float64        `json:"limit_price"`
	Budget     float64        `json:"budget"`
}

// AddParams requires an explicit maximum or exact additional quantity.
// Current size is daemon-owned.
type AddParams struct {
	StopPrice        float64        `json:"stop_price,omitempty"`
	AdaptivePriority string         `json:"adaptive_priority,omitempty"`
	Max              bool           `json:"max,omitempty"`
	Contract         ContractParams `json:"contract"`
	LimitPrice       float64        `json:"limit_price"`
	Quantity         int            `json:"quantity,omitempty"`
}

// StrategySpreadsParams names the underlying stock, as add.market takes it,
// and the exact option to buy, as add.market returned it.
type StrategySpreadsParams struct {
	Underlying ContractParams `json:"underlying"`
	Long       ContractParams `json:"long"`
}

// StrategySpreadPlanParams are the two exact contracts (as strategy.spreads
// returns them), the net debit per spread and the budget in USD, fees included.
type StrategySpreadPlanParams struct {
	Long       ContractParams `json:"long"`
	Short      ContractParams `json:"short"`
	LimitPrice float64        `json:"limit_price"`
	Budget     float64        `json:"budget"`
}

// LendingMarketParams selects explicit symbols from the US borrowing feed.
type LendingMarketParams struct {
	Symbols []string `json:"symbols"`
}

// LendingScreenParams bounds discovery outside an optional explicit symbol set.
// MinRate is an annualized borrower percentage, not a lending yield or risk rule.
type LendingScreenParams struct {
	MinRate               float64  `json:"min_rate"`
	Limit                 int      `json:"limit"`
	Exclude               []string `json:"exclude,omitempty"`
	MinPrice              float64  `json:"min_price,omitempty"`
	MinAvgDollarVolume20D float64  `json:"min_avg_dollar_volume_20d,omitempty"`
	MinHighDates          int      `json:"min_high_dates,omitempty"`
	SortBy                string   `json:"sort_by,omitempty"`
	SortDir               string   `json:"sort_dir,omitempty"`
}

// ShortInterestScreenParams filters the FINRA publication before limiting rows.
type ShortInterestScreenParams struct {
	Limit                 int      `json:"limit"`
	SortBy                string   `json:"sort_by"`
	SortDir               string   `json:"sort_dir"`
	Exclude               []string `json:"exclude"`
	MinPrice              float64  `json:"min_price"`
	MinAvgDollarVolume20D float64  `json:"min_avg_dollar_volume_20d"`
	MinAverageVolume      int64    `json:"min_average_volume"`
	MinDaysToCover        float64  `json:"min_days_to_cover"`
	ListedOnly            bool     `json:"listed_only"`
}

// HoldingLock is one locked name. Symbol is the underlying and keys the lock.
type HoldingLock struct {
	Symbol    string `json:"symbol"`
	Role      string `json:"role"`
	ConID     int    `json:"con_id,omitempty"`
	Contracts []int  `json:"contracts,omitempty"`
	Held      *bool  `json:"held,omitempty"`
}

// AutomaticLock excludes new automatic orders only.
type AutomaticLock struct {
	Scope       string `json:"scope"`
	Symbol      string `json:"symbol"`
	ConID       int    `json:"con_id,omitempty"`
	AccountID   string `json:"account_id"`
	AccountMode string `json:"account_mode"`
}

// AutomaticLocksUpdate changes one exclusion, or imports an older Desk list.
type AutomaticLocksUpdate struct {
	Action string          `json:"action"`
	Lock   *AutomaticLock  `json:"lock,omitempty"`
	Locks  []AutomaticLock `json:"locks,omitempty"`
}

// HoldingLocksListRequest selects the automatic exclusions without reading
// the broker book to resolve the keep list.
type HoldingLocksListRequest struct {
	AutomaticOnly bool `json:"automatic_only,omitempty"`
}

// HoldingLocksReplaceRequest replaces the keep list under a revision fence.
type HoldingLocksReplaceRequest struct {
	Automatic        *AutomaticLocksUpdate `json:"automatic,omitempty"`
	Locks            []HoldingLock         `json:"locks"`
	ExpectedRevision int64                 `json:"expected_revision"`
	RequestID        string                `json:"request_id"`
}
