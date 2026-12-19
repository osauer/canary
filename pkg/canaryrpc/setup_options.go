// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// SetupOptionsParams selects a listing or an exact owner-chosen call tuple.
type SetupOptionsParams struct {
	Underlying ContractParams `json:"underlying"`
	Expiry     string         `json:"expiry,omitempty"`
	Strike     *float64       `json:"strike,omitempty"`
}

// SetupOptionsResult is bounded discovery evidence, never order authority.
// Quote is present only with Contract, at the exact-call stage.
type SetupOptionsResult struct {
	PriceIncrements []SetupOptionPriceIncrement `json:"price_increments,omitempty"`
	Version         int                         `json:"version"`
	Underlying      ContractParams              `json:"underlying"`
	AsOf            time.Time                   `json:"as_of"`
	Expiries        []SetupOptionExpiry         `json:"expiries"`
	Expiry          string                      `json:"expiry,omitempty"`
	Calls           []SetupOptionCall           `json:"calls"`
	Contract        *ContractParams             `json:"contract,omitempty"`
	Quote           *SetupOptionQuote           `json:"quote,omitempty"`
	Truncated       bool                        `json:"truncated,omitempty"`
}

// SetupOptionQuote is the one dated quote read for the exact selected call.
// Status is quoted only when bid and ask are both finite and positive, bid is
// at most ask, AsOf is no older than 60 seconds and DataType is a broker-labelled
// live, delayed, frozen or delayed-frozen mode. A missing quote carries no
// prices, so a zero never reads as a premium. It is display evidence for
// choosing a limit, never an order preview or order authority.
type SetupOptionQuote struct {
	Bid           *float64  `json:"bid,omitempty"`
	BidSize       *int      `json:"bid_size,omitempty"`
	AskSize       *int      `json:"ask_size,omitempty"`
	IV            *float64  `json:"iv,omitempty"`
	Delta         *float64  `json:"delta,omitempty"`
	ModelAsOf     time.Time `json:"model_as_of,omitzero"`
	ModelDataType string    `json:"model_data_type,omitempty"`
	Ask           *float64  `json:"ask,omitempty"`
	AsOf          time.Time `json:"as_of,omitzero"`
	DataType      string    `json:"data_type,omitempty"`
	Status        string    `json:"status"`
}

// SetupOptionCall is a listed strike and optional indicative quote evidence.
type SetupOptionCall struct {
	Strike float64   `json:"strike"`
	Bid    *float64  `json:"bid,omitempty"`
	Ask    *float64  `json:"ask,omitempty"`
	AsOf   time.Time `json:"as_of,omitzero"`
	Status string    `json:"status"`
}

// SetupOptionPriceIncrement is one broker price band for the resolved route.
type SetupOptionPriceIncrement struct {
	LowEdge   float64 `json:"low_edge"`
	Increment float64 `json:"increment"`
}

// SetupOptionExpiry is an observed standard-class expiry date.
type SetupOptionExpiry struct {
	Date string `json:"date"`
}
