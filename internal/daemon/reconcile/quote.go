// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"math"
	"time"
)

// quoteMaxAge bounds the distance between a quote and the sample it
// values. An evidence window, not a policy limit: five minutes of drift on
// a whole book is far below the divergence the comparison tests.
const quoteMaxAge = 5 * time.Minute

// FXQuote is one live quote of a currency against the base currency.
type FXQuote struct {
	Rate   float64 // base units per unit of the currency
	At     time.Time
	Source string
}

// validAt refuses a quote that says nothing a broker row would not (a unit
// rate) or that is too far from the sample in either direction: the read that
// takes the quote finishes just after the sample's own clock.
func (q FXQuote) validAt(asOf time.Time) bool {
	if !(q.Rate > 0) || math.IsInf(q.Rate, 0) || q.Rate == 1 || q.At.IsZero() || q.Source == "" {
		return false
	}
	return q.At.Sub(asOf).Abs() <= quoteMaxAge
}
