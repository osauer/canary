// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// SetupMarkoutsClock describes the capture schedule itself.
type SetupMarkoutsClock struct {
	// TrackingSince is when this daemon database began scheduling markouts;
	// earlier fills are never scheduled or backdated.
	TrackingSince time.Time `json:"tracking_since"`
	Pending       int       `json:"pending"`
	MaxPending    int       `json:"max_pending"`
	// NextTargetAt is the earliest pending target, when one exists.
	NextTargetAt       *time.Time `json:"next_target_at,omitempty"`
	CaptureLeadSeconds int        `json:"capture_lead_seconds"`
	MaxQuoteAgeSeconds int        `json:"max_quote_age_seconds"`
	RegularMinutes     int        `json:"regular_minutes"`
}

// SetupMarkoutsParams filters the markout read. Since is a YYYY-MM-DD date
// compared with the fill time at midnight America/New_York.
type SetupMarkoutsParams struct {
	OrderRef string `json:"order_ref,omitempty"`
	Since    string `json:"since,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
}

// SetupMarkoutsResult is the read-only markout ledger. Kind is always
// entry_diagnostic: these rows are not realized profit or accounting.
type SetupMarkoutsResult struct {
	Version int                  `json:"version"`
	Kind    string               `json:"kind"`
	Note    string               `json:"note"`
	AsOf    time.Time            `json:"as_of"`
	Clock   SetupMarkoutsClock   `json:"clock"`
	Targets []SetupMarkoutTarget `json:"targets"`
}

// SetupMarkoutTarget is one scheduled post-fill quote capture for one broker
// execution of a Canary-placed preview-path order. It is an entry diagnostic:
// a displayed quote at a later clock, not a fill, a realized result or an
// accounting value. Quantities are in shares or contracts; prices and the
// markout are in the contract currency.
type SetupMarkoutTarget struct {
	OrderRef string `json:"order_ref"`
	ExecID   string `json:"exec_id"`
	Horizon  string `json:"horizon"`
	Status   string `json:"status"`
	// Reason names the failing condition for a missing target.
	Reason string `json:"reason,omitempty"`
	// Mode is the broker mode (paper or live) of the fill.
	Mode     string         `json:"mode,omitempty"`
	Contract ContractParams `json:"contract"`

	// Side is the execution side, BUY or SELL. A BUY fill is a long and is
	// marked at the bid; a SELL fill is a short and is marked at the ask.
	Side           string    `json:"side"`
	MarkSide       string    `json:"mark_side"`
	FillQuantity   float64   `json:"fill_quantity"`
	FillPrice      float64   `json:"fill_price"`
	FillAt         time.Time `json:"fill_at"`
	FillTimeSource string    `json:"fill_time_source"`
	// Commission is the execution commission when the journal records it.
	Commission       *float64 `json:"commission,omitempty"`
	CommissionStatus string   `json:"commission_status"`

	Calendar    string    `json:"calendar,omitempty"`
	TargetAt    time.Time `json:"target_at,omitzero"`
	ScheduledAt time.Time `json:"scheduled_at"`
	ResolvedAt  time.Time `json:"resolved_at,omitzero"`

	ReadStartedAt time.Time `json:"read_started_at,omitzero"`
	ReadAt        time.Time `json:"read_at,omitzero"`
	QuoteAsOf     time.Time `json:"quote_as_of,omitzero"`
	DataType      string    `json:"data_type,omitempty"`
	Bid           *float64  `json:"bid,omitempty"`
	Ask           *float64  `json:"ask,omitempty"`
	BidSize       *float64  `json:"bid_size,omitempty"`
	AskSize       *float64  `json:"ask_size,omitempty"`
	MarkPrice     *float64  `json:"mark_price,omitempty"`
	// Markout is (mark - fill price) x signed fill quantity x multiplier, with
	// BUY quantities positive and SELL quantities negative, so a positive value
	// favours the fill. Commission is not included.
	Markout  *float64 `json:"markout,omitempty"`
	Currency string   `json:"currency,omitempty"`
}
