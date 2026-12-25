// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package scorebars keeps the daily closes the decision scorecard scores on.
//
// Cache.Fill works out what the ledger still needs and reads it, the market
// first, within the budget of one pass. A failed read keeps the bars of the
// last good one and is tried again later, less often while it lasts.
//
// The scorecard is in internal-docs/design/decision-scorecard.md.
package scorebars
