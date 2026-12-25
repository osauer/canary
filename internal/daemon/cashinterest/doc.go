// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package cashinterest reads what a currency's cash earns and what borrowing it
// costs from the broker's own statements. There is no setting for either.
//
// Two figures answer two questions. The tiers (TiersFrom, RatesFor) are the
// broker's live rates: what the next unit earns or costs at today's balance, for
// the account view, the cash policy page and the sweep's benefit. The measured
// rate (MeasureRates) is what a currency did earn or cost over its latest
// statement days, comparable between currencies, for ranking the loans that
// currency leveling repays.
//
// A rate the statements do not show is unavailable, with the reason, never zero.
package cashinterest
