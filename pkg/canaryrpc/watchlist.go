// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// Watchlist is the currently accepted owner list and optional mutation receipt.
type Watchlist struct {
	Version       int                 `json:"version"`
	Revision      int64               `json:"revision"`
	Symbols       []WatchlistContract `json:"symbols"`
	AsOf          time.Time           `json:"as_of"`
	RequestID     string              `json:"request_id,omitempty"`
	SavedRevision int64               `json:"saved_revision,omitempty"`
	Replay        bool                `json:"replay,omitempty"`
}

// WatchlistContract is an owner-selected underlying, not broker resolution.
// ConID zero explicitly means unresolved; positive identities are preserved.
type WatchlistContract struct {
	Symbol   string `json:"symbol"`
	ConID    int    `json:"con_id"`
	SecType  string `json:"sec_type"`
	Currency string `json:"currency"`
	Exchange string `json:"exchange"`
	// Instrument is filled on answers only and never stored: a list read and
	// written back drops it here.
	Instrument InstrumentID `json:"instrument,omitzero"`
}

// WatchlistReplaceRequest replaces the ordered list under an immutable revision fence.
type WatchlistReplaceRequest struct {
	Symbols          []WatchlistContract `json:"symbols"`
	ExpectedRevision int64               `json:"expected_revision"`
	RequestID        string              `json:"request_id"`
}
