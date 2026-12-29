// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"fmt"
	"reflect"
	"time"
)

// saveRules says for each stored kind when a save reaches the disk.
// [Store.SaveStateDocument] refuses a kind that is not here.
//
// The zero rule writes a document whose bytes differ from the stored one's.
// That is right for most kinds. A document that says when it was last read
// differs at every reading, so its rule names those fields and how long they
// may wait. everyCall is for the rare kind whose every save means something.
//
// Every time in a document is either in times or in counts, unless every call
// writes: TestEveryStoredTimeIsDecided (internal/daemon) reads them from the type the owner of
// the kind names with [StoredAs].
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
	}, counts: map[string]string{
		"last_good.as_of": "IBKR's own time of the file: a later one is a new file",
		"dates.*.as_of":   "IBKR's own time of the file that day's rates came from",
	}},
	// The exercise opportunities, refreshed every two minutes with the market
	// open or shut. The policy and the trading status stand in it twice. The
	// policy file is read again twice a minute, which sets loaded_at too.
	// last_order_event ends in the time of the order journal's newest entry,
	// and the journal, which keeps it, records a waiting order's unchanged
	// answer every five minutes; what an order event changes here (the open
	// orders, a holding, a blocker) is a change of its own. So is the account
	// value and the order cap beside nlv_as_of. A preview sets checked_at of the
	// permission it shows; the permission's own document keeps that time, and
	// what the preview changes about the permission is a change here.
	//
	// After a crash these are up to the wait too old until the first refresh,
	// which replaces them all. Nothing is decided on them before it: the app
	// marks a list older than five minutes, and an exercise is reviewed and
	// sent on a refresh of its own.
	"opportunities_current": {every: time.Hour, times: []string{
		"as_of",
		"opportunities.*.created_at",
		"policy_status.loaded_at",
		"policy_status.last_checked_at",
		"trading.last_order_event",
		"trading.order_limits.nlv_as_of",
		"trading.broker_permissions.*.checked_at",
		"status.as_of",
		"status.policy.loaded_at",
		"status.policy.last_checked_at",
		"status.trading.last_order_event",
		"status.trading.order_limits.nlv_as_of",
		"status.trading.broker_permissions.*.checked_at",
	}, counts: map[string]string{
		"trading.order_limits.override_expires_at":        "when a raised order cap ends",
		"status.trading.order_limits.override_expires_at": "when a raised order cap ends",
	}},
	// What IBKR permits the account, by class of instrument. The daemon checks
	// at each start by a clock it does not store, and the order of two answers
	// about one class rests on this one.
	"broker_permissions": {counts: map[string]string{
		"*.checked_at": "which of two answers about a class is the newer",
	}},
	"mandate_breach_episode": {counts: map[string]string{
		"at": "when the breach began that may hold unattended sending",
	}},
	"mandate_status": {counts: map[string]string{
		"since": "how long the verdict has read as it does",
	}},
	// The app reports at each send and receipt, and between them so that the
	// newest report shows the app is still there.
	"push_delivery_proof": {counts: map[string]string{
		"status": "one report as the app made it: which is newer, when the app last spoke and when a phone was last reached",
	}},
	"policy_dir_adoption": {counts: map[string]string{
		"*.at": "when an old policy file was settled, once for each file",
	}},
	"mandate_defaults": {counts: map[string]string{
		"*": "when a file had a batch of defaults; one without a time is written again",
	}},
	"core_contract": {counts: map[string]string{
		"at": "when IBKR first named this line; it is saved with a new line only",
	}},
	"core_target": {counts: map[string]string{
		"frozen_at":      "when the month was decided; sent orders are looked for from then on",
		"row.decided_at": "when the month's row was recorded",
	}},
	"governance_nudges": {counts: map[string]string{
		"shadow.occurred_at":               "when the episode began that a notice names",
		"confirmed_coverage.coverage_from": "from when on new account flows are told",
		"confirmed_events.*.occurred_at":   "when a flow was confirmed",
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
	// counts are the other times: the fields where a new time alone is saved,
	// each with why. Under a rule without a pace a path stands for all below
	// it too.
	counts map[string]string
	// every is how old the stored times may grow while nothing else changes.
	// Only a crash can leave them older than what was served.
	every time.Duration
}

// storedTypes has the Go type of each kind's document.
var storedTypes = map[string]reflect.Type{}

// StoredAs says that a document of kind is the JSON of a T. The package that
// owns T says so once, in a package variable beside the kind.
func StoredAs[T any](kind string) struct{} {
	if known, ok := storedTypes[kind]; ok {
		panic(fmt.Sprintf("corestore: state kind %q is stored as %v already", kind, known))
	}
	storedTypes[kind] = reflect.TypeFor[T]()
	return struct{}{}
}

// StoredKind is a declared kind as the test of its times reads it.
type StoredKind struct {
	Type             reflect.Type
	EveryCall, Paced bool
	Times            []string
	Counts           map[string]string
}

// StoredKinds has every kind that has a rule or a type.
func StoredKinds() map[string]StoredKind {
	out := map[string]StoredKind{}
	for kind, doc := range storedTypes {
		out[kind] = StoredKind{Type: doc}
	}
	for kind, rule := range saveRules {
		out[kind] = StoredKind{storedTypes[kind], rule.everyCall != "", rule.every > 0, rule.times, rule.counts}
	}
	return out
}
