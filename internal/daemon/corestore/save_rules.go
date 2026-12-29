// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import "time"

// saveRules says for each stored kind when a save reaches the disk.
// [Store.SaveStateDocument] refuses a kind that is not here.
//
// The zero rule writes a document whose bytes differ from the stored one's.
// That is right for most kinds. A document that says when it was last read
// differs at every reading, so its rule names those fields and how long they
// may wait. everyCall is for the rare kind whose every save means something.
var saveRules = map[string]saveRule{
	// IBKR's whole short-stock file and a week of its rates. A new file, a
	// first failure and another failure are changes; the same file or failure
	// read again is not. The wait is the age at which the fees count as stale.
	// After a crash the older times allow one download sooner than its retry
	// wait; no fee counts as newer, or for longer, because of them.
	"borrow_fees.current.v1": {every: 90 * time.Minute, times: []string{
		"last_good.fetched_at",
		"last_attempt.attempted_at",
		"last_attempt.completed_at",
		"last_attempt.next_attempt",
		"last_attempt.failure.failed_at",
	}},
	// The writer (regimecore) still makes the raw call.
	"regime_snapshot.current.v1": {everyCall: "the stored time says how fresh the regime is, and each revision is one publication that its projections are bound to"},
}

// saveRule is when a save of one kind is written.
type saveRule struct {
	// everyCall, when set, is why every save writes, unchanged bytes included.
	everyCall string
	// times are the fields that say only when something was read. A path is
	// field names joined by dots; "*" stands for every entry of a map or list.
	// All a path does not name counts as a change, a field added later
	// included.
	times []string
	// every is how old the stored times may grow while nothing else changes.
	// Only a crash can leave them older than what was served.
	every time.Duration
}
