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
	"daily_pnl_close_capture": {counts: map[string]string{
		"captures.*": "one session's close and when its figure was seen, kept once a session",
	}},
	"daily_pnl_health": {counts: map[string]string{
		"failure.as_of": "when the failure was found; only a newer figure ends it",
	}},
	"account_intraday": {counts: map[string]string{
		"scopes.*.sessions":   "the hours of a session and the time of each point on its line",
		"scopes.*.updated_at": "which account's line is dropped when there are too many; it is saved with a new point",
	}},
	"cash_sweep_fee_rates": {counts: map[string]string{
		"*.observed_at": "which of two fees for one bill is the newer",
	}},
	"flex_fetch": {counts: map[string]string{
		"last_attempt": "the wait before IBKR is asked again counts from it",
		"last_success": "when IBKR last gave a statement",
		"target_date":  "the day whose statement is being fetched",
		"coverage_to":  "the day the statements reach; a drawdown is judged by it",
		"next_attempt": "IBKR is not asked before it",
	}},
	"mandate_history": {counts: map[string]string{
		"fetched_at": "saved with the closes of a new session, once for each series",
	}},
	"mandate_history_refusals": {counts: map[string]string{
		"*.at": "when IBKR refused, once a session",
	}},
	"market_tape.archive.v1": {counts: map[string]string{
		"started_at":     "when collection began",
		"last_stored_at": "saved with a new capture only",
	}},
	"borrow_fee_tws.current.v1": {counts: map[string]string{
		"last_good":     "IBKR's time of the fee, and when it was read, once for each request",
		"last_attempts": "one request to TWS; the next waits its time from here, or TWS counts it as a pacing violation",
	}},
	"setup_markouts.schedule.v1": {counts: map[string]string{
		"tracking_since": "an earlier fill is never measured",
		"pending":        "when a fill is due to be measured, and what it was filled on",
	}},
	"edge_forward_tests": {counts: map[string]string{
		"scopes": "only decisions after a rule was registered count for it",
	}},
	"edge_session_stamps": {counts: map[string]string{
		"sessions": "one record a session, never written again",
	}},
	"edge_level_bars": {counts: map[string]string{
		"sessions": "the time of each bar, and when its session was read, once",
	}},
	"edge_replay_history": {counts: map[string]string{
		"as_of": "the newest source of the bars; it is saved with new bars only",
	}},
	// The orders staged in TWS. Each step of one is recorded before or after it
	// happens. A step that finds its record in place writes nothing, and is
	// refused all the same while the store is blocked.
	"order_staging": {counts: map[string]string{
		"orders":      "when an order was staged, from which the limits count it, and last heard of",
		"switched_at": "when staging was switched on or off",
		"pinned_at":   "when staging was tied to its account",
	}},
	"earnings_dates.current.v1": {everyCall: "a proof in it names the revision it was saved as, and each save is one revision"},
	"edge_publication": {counts: map[string]string{
		"windows":                "the times of the owner's own trades and of the figures judged",
		"local_context_as_of":    "when the protection beside the trades was read, which the view shows",
		"last_full_revalidation": "when every close was last read again",
		"updated_at":             "saved with a new publication",
	}},
	"edge_bar_cache": {counts: map[string]string{
		"contracts":              "the time of each bar, and when its name was read, failed or is due again",
		"market_context":         "the time of each bar, and when its name was read, failed or is due again",
		"parked":                 "the closes of another account's trades, with the same times",
		"last_full_revalidation": "every close is read again a fixed time after it",
	}},
	"edge_flex_acquisition": {counts: map[string]string{
		"anchor_date":            "the day the older statements are counted back from",
		"next_attempt":           "IBKR is not asked before it",
		"last_full_revalidation": "when all statements were last fetched again",
	}},
	"scorecard_bars": {counts: map[string]string{
		"names":   "the time of each bar, and when its name was read, failed or is due again",
		"market":  "the time of each bar, and when its name was read, failed or is due again",
		"sectors": "the time of each bar, and when its name was read, failed or is due again",
	}},
	"scorecard_publication": {counts: map[string]string{
		"result":     "the times of the decisions judged and of the evidence",
		"updated_at": "saved with a new publication",
	}},
	"breadth_spx.snapshot.current.v1": {counts: map[string]string{
		"as_of":         "the session the reading is of; a restart shows its age",
		"participation": "when the prices were seen and the reading recorded",
	}},
	"breadth_spx.windows.current.v2": {counts: map[string]string{
		"as_of":   "saved with new bars only",
		"windows": "the day of each bar",
	}},
	"breadth_spx.history.current.v2": {counts: map[string]string{
		"points": "when each day's prices were seen and its reading recorded",
	}},
	"spx_members.current.v1": {counts: map[string]string{
		"as_of": "how old the list of members is",
	}},
	"spx_sectors.current.v1": {counts: map[string]string{
		"as_of": "how old the list of sectors is; a build's own list replaces an older one",
	}},
	"entitlement_gaps": {counts: map[string]string{
		"gaps": "when a gap was warned about; the next warning waits a day from it",
	}},
	"contract_cache.current.v3": {counts: map[string]string{
		"": "the JSON is pkg/ibkr's own; its store saves only contracts that changed, and stamps them",
	}},
	"lending_contract_verdicts": {counts: map[string]string{
		"verdicts": "when IBKR last did not know a contract; it is not asked again for a time from it",
	}},
	"macro_public_sources_v1": {counts: map[string]string{
		"batch":             "when each figure was or will be published",
		"source":            "when the source was read and is due again; macroSaveDue holds back a reading that brought nothing",
		"failure.failed_at": "when the source failed",
	}},
	"data_health.diagnostics.v1": {counts: map[string]string{
		"*.first_observed": "since when a source is watched",
		"*.last_success":   "when it last worked; datahealth holds back a save for this alone",
		"*.transitions":    "when it failed and recovered",
	}},
	"fx_rates.current.v1": {counts: map[string]string{
		"rates": "how old each rate is, by which a restart may use it",
	}},
	"reg_sho.current.v1": {counts: map[string]string{
		"entry": "the list's own date, and the age by which it is read again",
	}},
	"trading_halts.current.v1": {counts: map[string]string{
		"entry": "when each halt began and ends, and when the list was read; marketevents holds back a list that says nothing new",
	}},
	"borrow_inventory.current.v1": {counts: map[string]string{
		"observed_at": "the newest answer; marketevents saves one every quarter of an hour",
		"records":     "when each share count was seen",
	}},
	"regime_streaks.current.v1": {counts: map[string]string{
		"as_of":                 "when the streaks were last counted, once a publication",
		"snapshot_published_at": "the one publication they were counted on",
		"entries":               "when a row was last in a band, from which its age is told",
	}},
	"regime_hmds.current.v1": {counts: map[string]string{
		"bars":       "the day of each bar",
		"fetched_at": "the age by which a history is read again",
	}},
	"regime_official_series.current.v1": {counts: map[string]string{
		"points":     "the day of each figure",
		"fetched_at": "the age by which a series is read again",
		"refusal":    "since when a source refuses, and when it may be asked again",
	}},
	"gamma_zero.current.v1": {counts: map[string]string{
		"result": "when the options and the price were read, which every view of it shows",
	}},
	"gamma_expiry_grid.current.v1": {counts: map[string]string{
		"as_of": "the age by which the expiries are read again",
	}},
	"gamma_open_interest.current.v1": {counts: map[string]string{
		"contracts":  "how old an open interest is, by which it may still be used",
		"updated_at": "saved with new figures only",
	}},
	"cash_sweep_us_bill_universe_v1": {counts: map[string]string{
		"fetched_at": "a bill list older than two days is not used",
	}},
	"bond_yield_records_v1": {},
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
