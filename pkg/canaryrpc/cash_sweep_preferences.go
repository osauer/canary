// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// CashSweepPreferences describes ordering, never sweep or broker readiness.
type CashSweepPreferences struct {
	Revision          int64     `json:"revision"`
	CurrencyPriority  *string   `json:"currency_priority"`
	EffectivePriority string    `json:"effective_priority"`
	Source            string    `json:"source"`
	Writable          bool      `json:"writable"`
	Reason            string    `json:"reason,omitempty"`
	AsOf              time.Time `json:"as_of"`
	RequestID         string    `json:"request_id,omitempty"`
	SavedRevision     int64     `json:"saved_revision,omitempty"`
	Replay            bool      `json:"replay,omitempty"`
}

// SetCashSweepPriorityRequest names one immutable settings edit. A nil priority
// clears the runtime override; the remaining protection policy stays unchanged.
type SetCashSweepPriorityRequest struct {
	CurrencyPriority *string `json:"currency_priority"`
	ExpectedRevision int64   `json:"expected_revision"`
	RequestID        string  `json:"request_id"`
}
