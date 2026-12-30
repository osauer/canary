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
	// IBKR's whole short-stock file and a week of its rates. IBKR publishes a
	// new file every quarter hour of the US session, and the next one replaces
	// it, so the file and the rates wait as whole parts. A first failure,
	// another failure and the first success after one are changes. The fees are
	// read from memory; the disk is read at a start only. The daemon's clock
	// writes the session's last file within a minute or so of the close, and the
	// next session ends before the wait of a day does.
	//
	// After a crash the fees read as of the last save until the next download.
	// A start in the session downloads at once, unless the last save is a
	// failure that still waits for its retry. A start after the close, before
	// that session's last file was written, has the older file until the next
	// open. Its own time stands beside it, and it reads as stale when it is of
	// an earlier session. A fee seen below a threshold since the last save is
	// forgotten, so the lending screen can count that day, and the days before
	// it, as high. That count filters and sorts the screen; no order or limit
	// reads it.
	"borrow_fees.current.v1": {every: 24 * time.Hour, times: []string{
		"last_good",
		"dates",
		"last_attempt.attempted_at",
		"last_attempt.completed_at",
		"last_attempt.next_attempt",
		"last_attempt.failure.failed_at",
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
	// The proposal engine refreshes twice a minute and holds a refresh back
	// itself: what must not wait is a short list among a great many measured
	// figures (proposallog.ProposalsDigest).
	"trade_proposals_current": {everyCall: "the proposal engine saves only a refresh that is due"},
	// The stops Canary took away for a sale, each stored before its stop is
	// changed and again before a stop is sent in its place. Nothing here may
	// wait: a crash would lose a stop, or send it twice.
	"stop_restores": {counts: map[string]string{
		"restores.*.at":                       "when the stop was changed; its day bounds the attempt",
		"restores.*.attempted_at":             "when the one attempt was used",
		"restores.*.ended_at":                 "how long an ended record still explains a gap",
		"restores.*.stop.trail.stop_price_at": "when the stop's level was read, before the change",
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
	// The app reports at each send and receipt, and every five minutes between
	// them so that the newest report shows the app is still there. Such a report
	// brings only its two times. The status is served from memory. After a crash
	// the app reads as last seen up to the wait earlier, until its next report,
	// and not as silent, which the status says after a quarter of an hour.
	"push_delivery_proof": {every: 10 * time.Minute, times: []string{
		"status.proof.reported_at",
		"status.received_at",
	}, counts: map[string]string{
		"status.proof.intake_rejected_since":    "since when alerts are refused",
		"status.proof.last_alert_sent_at":       "when an alert was last sent",
		"status.proof.last_diagnostic_sent_at":  "when a test notice was last sent",
		"status.proof.last_displayed.at":        "when a phone last showed a notice",
		"status.proof.last_displayed.device_at": "the same by the phone's own clock",
		"status.proof.last_opened.at":           "when a notice was last opened",
		"status.proof.last_opened.device_at":    "the same by the phone's own clock",
		"status.proof.last_sent.at":             "when anything was last sent",
		"status.proof.recent.*.acknowledged_at": "when the notice was answered",
		"status.proof.recent.*.displayed_at":    "when the notice was shown",
		"status.proof.recent.*.opened_at":       "when the notice was opened",
		"status.proof.recent.*.sent_at":         "when the notice was sent",
		"status.proof.silent_since":             "since when no alert can have reached a phone",
		"status.proof.subscription_expired_at":  "when a phone's subscription ended",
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
	// The state of one account and mode. An account read that brings the same
	// figures moves only these. After a crash the drawdown brake reads the same
	// equity, stamped up to the wait earlier; an age limit on it can only refuse
	// sooner, and the first new reading replaces it.
	"risk_capital": {every: 5 * time.Minute, times: []string{
		"state.last_equity_as_of",
		"state.daily_valuation.*.as_of",
		"state.daily_valuation.*.positions.*.observed_at",
		"state.daily_valuation.*.currencies.*.fx_observed_at",
		"state.mandate.last_observation.at",
		"state.mandate_owner_sleeve.last_at",
	}, counts: map[string]string{
		"state.genesis_at":                                  "when the record of this account began",
		"state.peak_as_of":                                  "the reading that set the peak the drawdown is measured from",
		"state.latched_at":                                  "when the drawdown brake engaged; the statement of that day decides it",
		"state.overrides.*.granted_at":                      "when a limit was lifted",
		"state.overrides.*.expires_at":                      "when the limit is back",
		"state.statement_coverage_to":                       "the day the statements reach, by which the brake is decided",
		"state.mandate.hwm_as_of":                           "the reading that set the mandate's high",
		"state.mandate.pending_high_at":                     "since when a new high waits to be confirmed; the wait counts from it",
		"state.mandate.flow_suspect.at":                     "when an unexplained move was found; a statement of that day explains it",
		"state.mandate.flow_suspect.base.at":                "the reading the move is measured from",
		"state.mandate.flow_suspect.pnl_reset_ambiguous_at": "the reading a statement must cover to settle the move",
		"state.mandate_owner_sleeve.hwm_as_of":              "the reading that set the sleeve's high",
		"state.mandate_owner_sleeve.pending_high_at":        "since when a new high waits to be confirmed; the wait counts from it",
		"state.mandate_owner_sleeve.engaged_at":             "when the sleeve's stop engaged",
	}},
	// The valuations of an account that its statements have left behind. A day in
	// it no longer changes; the document does, once a day, when a day joins it
	// or grows too old.
	"risk_capital_valuations": {counts: map[string]string{
		"daily_valuation.*.as_of":                       "the last reading of that day",
		"daily_valuation.*.positions.*.observed_at":     "when that day's last mark was read",
		"daily_valuation.*.currencies.*.fx_observed_at": "when that day's last rate was read",
	}},
	// The alerts and what became of them. An evaluation that changes none moves
	// the clocks, the cursors of its inputs and the counters. An alert's
	// evidence waits with them: a producer hashes the figures behind an alert
	// into it, so on an open market it moves with the prices while the alert
	// stands as it stood. A new, reopened, escalated or recovered alert changes
	// another field and is stored with its evidence. The observation
	// fingerprint hashes these clocks; what else it covers stands beside it.
	//
	// The cursors and the counters are named as whole parts: all in them is
	// bookkeeping of evaluations, so a field added there waits as well.
	//
	// After a crash an alert has the state, severity and occurrence it had, with
	// evidence and times up to the wait older, and a source whose time has run
	// out reads as stale. The next evaluation of each source brings them up to
	// date. Until then the app keeps what it last showed: it refuses an alert
	// observed before one it has, by seconds or by an hour. The counters lose
	// what they counted since the last save.
	"alert_episode_registry": {every: time.Hour, times: []string{
		"updated_at",
		"scopes.*.as_of",
		"scopes.*.coverage.as_of",
		"scopes.*.source_states.*.input_as_of",
		"scopes.*.source_states.*.observed_at",
		"scopes.*.source_states.*.evidence_as_of",
		"scopes.*.source_states.*.fresh_until",
		"scopes.*.input_cursors",
		"scopes.*.commissioning_metrics",
		"scopes.*.episodes.*.evidence_fingerprint",
		"scopes.*.episodes.*.evidence_as_of",
		"scopes.*.episodes.*.observed_at",
		"scopes.*.episodes.*.last_source_observed_at",
		"scopes.*.episodes.*.last_observation_fingerprint",
	}, counts: map[string]string{
		"scopes.*.episodes.*.state_changed_at": "when an alert opened, escalated or recovered",
		"legacy_unscoped.migrated_at":          "when an older register was set aside, once",
		"legacy_unscoped.document":             "that register as it was, never read again",
	}},
	// Alerts that recovered and that nobody has observed for a week. One in it no
	// longer changes; the document does when an alert joins it, once a day at
	// most, or comes back.
	"alert_episodes_settled": {counts: map[string]string{
		"episodes.*.evidence_as_of":          "the evidence the alert recovered on",
		"episodes.*.state_changed_at":        "when the alert recovered",
		"episodes.*.observed_at":             "when it was last observed, by which the oldest leave the register",
		"episodes.*.last_source_observed_at": "an older observation of it is refused",
	}},
	"governance_nudges": {counts: map[string]string{
		"shadow.occurred_at":               "when the episode began that a notice names",
		"confirmed_coverage.coverage_from": "from when on new account flows are told",
		"confirmed_events.*.occurred_at":   "when a flow was confirmed",
	}},
	"daily_pnl_close_capture": {counts: map[string]string{
		"captures.*.captured_at":   "when the figure was seen, kept once a session",
		"captures.*.session_close": "the close the figure belongs to",
	}},
	"daily_pnl_health": {counts: map[string]string{
		"failure.as_of": "when the failure was found; only a newer figure ends it",
	}},
	"account_intraday": {counts: map[string]string{
		"scopes.*.updated_at":             "which account's line is dropped when there are too many; it is saved with a new point",
		"scopes.*.sessions.*.close":       "when the session closed",
		"scopes.*.sessions.*.open":        "when the session opened",
		"scopes.*.sessions.*.points.*.at": "where the point stands on the day's line",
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
		"last_stored_at": "when a collection pass was last stored, which the history shows",
	}},
	"borrow_fee_tws.current.v1": {counts: map[string]string{
		"last_attempts.*.attempted_at": "when TWS was asked; a second request too soon is a pacing violation",
		"last_attempts.*.completed_at": "when TWS answered; the wait counts from it",
		"last_attempts.*.next_attempt": "TWS is not asked before it",
		"last_good.*.as_of":            "IBKR's own time of the fee",
		"last_good.*.observed_at":      "when the fee was read, once for each request",
	}},
	"setup_markouts.schedule.v1": {counts: map[string]string{
		"tracking_since":            "an earlier fill is never measured",
		"pending.*.fill_at":         "when the order was filled",
		"pending.*.quote_as_of":     "when the price measured against was quoted",
		"pending.*.read_at":         "when the measurement was read",
		"pending.*.read_started_at": "when the measurement began",
		"pending.*.resolved_at":     "when the measurement ended",
		"pending.*.scheduled_at":    "when the fill was put on the schedule",
		"pending.*.target_at":       "when the fill is due to be measured",
	}},
	"edge_forward_tests": {counts: map[string]string{
		"scopes.*.*.registered_at": "only decisions after it count for the rule",
	}},
	"edge_session_stamps": {counts: map[string]string{
		"sessions.*.closed_at":   "when the session closed",
		"sessions.*.recorded_at": "when the record was made, once a session",
		"sessions.*.served_at":   "when the stage recorded was measured",
	}},
	"edge_level_bars": {counts: map[string]string{
		"sessions.*.bars.*.t": "the time of the bar",
		"sessions.*.read_at":  "when the session was read, once",
	}},
	"edge_replay_history": {counts: map[string]string{
		"as_of": "the newest source of the bars; it is saved with new bars only",
	}},
	// The orders staged in TWS. Each step of one is recorded before or after it
	// happens. A step that finds its record in place writes nothing, and is
	// refused all the same while the store is blocked.
	"order_staging": {counts: map[string]string{
		"switched_at":        "when staging was switched on or off",
		"pinned_at":          "when staging was tied to its account",
		"orders.*.seen_at":   "when the broker last said something new of the order",
		"orders.*.staged_at": "when the order was staged, from which the limits count it",
	}},
	"prepared_proposal_v1":        {everyCall: "it is written once for a reference, and deleted a fixed time after the store's own stamp"},
	"prepared_leveling_bundle_v1": {everyCall: "each save is a step of its one submission: the revision it moves is what refuses a second one, and it is deleted a fixed time after the store's own stamp"},
	"earnings_dates.current.v1":   {everyCall: "a proof in it names the revision it was saved as, and each save is one revision"},
	// The review of past trades, the largest document here, made anew at each
	// start, reconnect, statement and US close, often from the same evidence. A
	// reader is shown the times of the last rebuild, saved or not
	// (NewestStateDocument). What the protection said is a change of its own:
	// its fingerprint stands beside local_context_as_of. After a crash the times
	// are up to the wait too old until the first rebuild, which runs at the start.
	"edge_publication": {every: 12 * time.Hour, times: []string{
		"local_context_as_of",
		"updated_at",
	}, counts: map[string]string{
		"last_full_revalidation":                                  "when every close was last read again",
		"windows.*.account.actual_from":                           "the first day the statements cover",
		"windows.*.account.actual_to":                             "the last day the statements cover",
		"windows.*.account.requested_from":                        "the first day asked for",
		"windows.*.as_of":                                         "when these figures were made",
		"windows.*.changes.*.executed_at":                         "when the owner traded",
		"windows.*.changes.*.position.closed_at":                  "when the position was closed",
		"windows.*.changes.*.position.opened_at":                  "when the position was opened",
		"windows.*.changes.*.protection_context.evidence_at":      "the newest record of the protection the trade was made under",
		"windows.*.changes.*.scores.*.horizon_day":                "the day the trade is judged on",
		"windows.*.changes.*.scores.*.market_context.*.end_day":   "the last day the market is compared over",
		"windows.*.changes.*.scores.*.market_context.*.start_day": "the first day the market is compared over",
		"windows.*.findings.*.executed_at":                        "when the owner traded",
		"windows.*.findings.*.market_context.*.end_day":           "the last day the market is compared over",
		"windows.*.findings.*.market_context.*.start_day":         "the first day the market is compared over",
		"windows.*.options.cycles.cycles.*.closed_at":             "when the position was closed",
		"windows.*.options.cycles.cycles.*.opened_at":             "when the position was opened",
		"windows.*.options.open.positions.*.snapshot_date":        "the day the open options were valued",
		"windows.*.options.open.snapshot_date":                    "the day the open options were valued",
		"windows.*.options.realized.episodes.*.activity_from":     "the first trade of the episode",
		"windows.*.options.realized.episodes.*.activity_to":       "the last trade of the episode",
	}},
	// A rebuild reads one series after the other and saves them together
	// (decisioncloses.EdgeSaves). The times stay in counts: the next rebuild
	// plans its requests by the stored ones.
	"edge_bar_cache": {counts: map[string]string{
		"last_full_revalidation":               "every close is read again a fixed time after it",
		"contracts.*.bars.*.day":               "the day of the bar",
		"contracts.*.failed_at":                "when a read of the name failed",
		"contracts.*.fetched_at":               "when the name was read, by which it is read again",
		"contracts.*.full_revalidated_at":      "when all its closes were last read again",
		"market_context.*.bars.*.day":          "the day of the bar",
		"market_context.*.failed_at":           "when a read of the name failed",
		"market_context.*.fetched_at":          "when the name was read, by which it is read again",
		"market_context.*.full_revalidated_at": "when all its closes were last read again",
		"parked.*.*.bars.*.day":                "the day of the bar",
		"parked.*.*.failed_at":                 "when a read of the name failed",
		"parked.*.*.fetched_at":                "when the name was read, by which it is read again",
		"parked.*.*.full_revalidated_at":       "when all its closes were last read again",
	}},
	"edge_flex_acquisition": {counts: map[string]string{
		"anchor_date":            "the day the older statements are counted back from",
		"next_attempt":           "IBKR is not asked before it",
		"last_full_revalidation": "when all statements were last fetched again",
	}},
	"scorecard_bars": {counts: map[string]string{
		"market.bars.*.day":    "the day of the bar",
		"market.failed_at":     "when a read of the name failed",
		"market.fetched_at":    "when the name was read, by which it is read again",
		"market.retry_at":      "the name is not asked for before it",
		"names.*.bars.*.day":   "the day of the bar",
		"names.*.failed_at":    "when a read of the name failed",
		"names.*.fetched_at":   "when the name was read, by which it is read again",
		"names.*.retry_at":     "the name is not asked for before it",
		"sectors.*.bars.*.day": "the day of the bar",
		"sectors.*.failed_at":  "when a read of the name failed",
		"sectors.*.fetched_at": "when the name was read, by which it is read again",
		"sectors.*.retry_at":   "the name is not asked for before it",
	}},
	// The scores of past decisions, made anew every two hours and after each
	// Edge pass, mostly from the same statements and closes. A reader is shown
	// the times of the last pass, saved or not (NewestStateDocument). A close
	// that moves a score, a name that fails or recovers and another answer to a
	// failed read are changes of their own; when a name is asked for again is
	// decided by scorecard_bars, never by the copy here. After a crash the times
	// are up to the wait too old until the first pass, which runs at the start.
	"scorecard_publication": {every: 12 * time.Hour, times: []string{
		"updated_at",
		"result.as_of",
		"result.history.last_fetched_at",
		"result.history.failures.*.failed_at",
		"result.history.failures.*.retry_at",
	}, counts: map[string]string{
		"result.decisions.*.entry.session_day":    "the session the decision was made in",
		"result.decisions.*.executed_at":          "when the owner traded",
		"result.decisions.*.scores.*.horizon_day": "the day the decision is judged on",
		"result.evidence_to":                      "the last day the statements cover",
	}},
	"breadth_spx.snapshot.current.v1": {counts: map[string]string{
		"as_of":                           "the session the reading is of; a restart shows its age",
		"participation.input_observed_at": "when the prices were seen",
		"participation.recorded_at":       "when the reading was recorded",
	}},
	"breadth_spx.windows.current.v2": {counts: map[string]string{
		"as_of":                        "saved with new bars only",
		"windows.*.bars.*.observed_at": "when the bar was read, once",
	}},
	"breadth_spx.history.current.v2": {counts: map[string]string{
		"points.*.participation.input_observed_at": "when that day's prices were seen",
		"points.*.participation.recorded_at":       "when that day's reading was recorded, once",
	}},
	"spx_members.current.v1": {counts: map[string]string{
		"as_of": "how old the list of members is",
	}},
	"spx_sectors.current.v1": {counts: map[string]string{
		"as_of": "how old the list of sectors is; a build's own list replaces an older one",
	}},
	"entitlement_gaps": {counts: map[string]string{
		"gaps.*": "when a gap was warned about; the next warning waits a day from it",
	}},
	// The contracts IBKR has described, nearly all of them option listings kept
	// until they expire. New listings arrive through the session and the expired
	// ones leave each night. They wait: the contract store serves them from
	// memory, and a crash costs one contract request for each expiry listed since
	// the last save, or one for a listing resolved alone. An order's contract is
	// asked of IBKR afresh. A stock's or an index's contract is saved at once,
	// so a start does not go back to one IBKR has replaced.
	"contract_cache.current.v3": {every: 24 * time.Hour, times: []string{
		"as_of",
		"options",
	}},
	"lending_contract_verdicts": {counts: map[string]string{
		"verdicts.*": "when IBKR last did not know the contract; it is not asked again for a time from it",
	}},
	// What one public source published. The Federal Reserve calendar is about 3 MB
	// and is read every five minutes. The times matter only to the next start,
	// which reads every source again. A content network may give the same content
	// another tag at every read; an older one costs the next start one full read at
	// most. A failed read counts itself, so it is a change.
	//
	// After a crash a source reads as of the last save, and so as stale, until the
	// first read at the start. A source read hourly at most does not wait: its
	// next attempt binds the start (Server.refreshMacroSource).
	"macro_public_sources_v1": {every: 12 * time.Hour, times: []string{
		"source.last_attempt",
		"source.last_success",
		"source.valid_until",
		"source.next_attempt",
		"batch.events.*.retrieved_at",
		"batch.publications.*.retrieved_at",
		"batch.etag",
		"batch.last_modified",
	}, counts: map[string]string{
		"failure.failed_at":                 "when the source failed",
		"batch.events.*.scheduled_at":       "when the figure is due",
		"batch.publications.*.published_at": "when the figure was published",
		"source.first_failure":              "since when the source fails",
	}},
	// What each source did, looked at every 30 seconds. The store is read at a
	// start only. The transitions wait here because the recent ones stand in
	// data_health.recent.v1, which is saved at once. After a crash a source reads
	// as unknown until it reports again, and until then its last success is up to
	// the wait older than it was; no transition is lost.
	"data_health.diagnostics.v1": {every: time.Hour, times: []string{
		"*.last_success",
		"*.transitions",
		"*.truncated",
	}, counts: map[string]string{
		"*.first_observed": "since when a source is watched",
	}},
	"data_health.recent.v1": {counts: map[string]string{
		"transitions.*.*.at": "when the source failed or recovered",
	}},
	"fx_rates.current.v1": {counts: map[string]string{
		"rates.*.at": "how old the rate is, by which a restart may use it; fxrates holds back a save for this alone",
	}},
	"reg_sho.current.v1": {counts: map[string]string{
		"entry.as_of":      "the list's own date",
		"entry.fetched_at": "when the list was read, by which it is read again",
	}},
	// Nasdaq's list of halted names, read every minute. It stamps itself anew at
	// every read.
	"trading_halts.current.v1": {every: 15 * time.Minute, times: []string{
		"entry.as_of",
		"entry.fetched_at",
	}, counts: map[string]string{
		"entry.records.*.halted_at":           "when the halt began",
		"entry.records.*.resumption_quote_at": "when quotes come back",
		"entry.records.*.resumption_trade_at": "when trading comes back",
	}},
	"borrow_inventory.current.v1": {counts: map[string]string{
		"observed_at":     "the newest answer; marketevents saves one every quarter of an hour",
		"records.*.as_of": "when this share count was seen",
	}},
	"regime_streaks.current.v1": {counts: map[string]string{
		"as_of":                  "when the streaks were last counted, once a publication",
		"snapshot_published_at":  "the one publication they were counted on",
		"entries.*.last_band_at": "when a row was last in a band, from which its age is told",
	}},
	"regime_hmds.current.v1": {counts: map[string]string{
		"fetched_at":  "the age by which a history is read again",
		"bars.*.Time": "the time of the bar",
	}},
	"regime_official_series.current.v1": {counts: map[string]string{
		"fetched_at":                "the age by which a series is read again",
		"points.*.Date":             "the day of the figure",
		"refusal.failure.failed_at": "when the source refused",
		"refusal.next_attempt":      "the source is not asked before it",
		"refusal.since":             "since when the source refuses",
	}},
	"gamma_zero.current.v1": {counts: map[string]string{
		"result.as_of":           "when the figure was made, which every view of it shows",
		"result.insight.as_of":   "when the figure was made, which every view of it shows",
		"result.insight.spot_at": "when the price under it was read",
		"result.quality.as_of":   "when the figure was made, which every view of it shows",
		"result.spot_at":         "when the price under it was read",
	}},
	"gamma_expiry_grid.current.v1": {counts: map[string]string{
		"as_of": "the age by which the expiries are read again",
	}},
	"gamma_open_interest.current.v1": {counts: map[string]string{
		"updated_at":              "saved with new figures only",
		"contracts.*.observed_at": "how old an open interest is, by which it may still be used",
	}},
	"cash_sweep_us_bill_universe_v1": {counts: map[string]string{
		"fetched_at": "a bill list older than two days is not used",
	}},
	"bond_yield_records_v1": {},
	// Three of the documents derived from a regime snapshot. Each names the
	// publication it was derived from, by its revision and time, and a start
	// refuses one that names another; so a new publication is a change of each.
	"regime_snapshot.projections.v1": {counts: map[string]string{
		"snapshot_published_at": "the one publication every projection has accepted",
	}},
	"regime_snapshot.decision_projection.v1": {counts: map[string]string{
		"snapshot_published_at": "the one publication the decision is of",
	}},
	"rules_regime_stage": {counts: map[string]string{
		"as_of":                          "when the stage was last read, by which the rules take it as current or carried",
		"snapshot_published_at":          "the one publication the stage is of",
		"previous_as_of":                 "when the stage before was last read; it holds until every projection is stored",
		"previous_snapshot_published_at": "the publication before, which must be the one that was accepted",
	}},
	"regime_snapshot.current.v1": {everyCall: "the stored time says how fresh the regime is, and each revision is one publication that its projections are bound to"},
}

// saveRule is when a save of one kind is written.
type saveRule struct {
	// everyCall, when set, is why every save writes, unchanged bytes included.
	everyCall string
	// times are the fields that say only when something was read, or that it
	// was read once more, and the parts a source gives again when asked. A path
	// is field names joined by dots; "*" stands for every entry of a map or
	// list, and a path to a part takes the whole part. All a path does not name
	// counts as a change, a field added later included.
	times []string
	// counts are the other times: the fields where a new time alone is saved,
	// each with why. A path stands for one time, never for all below it.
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
	Type      reflect.Type
	EveryCall bool
	Times     []string
	Counts    map[string]string
}

// StoredKinds has every kind that has a rule or a type.
func StoredKinds() map[string]StoredKind {
	out := map[string]StoredKind{}
	for kind, doc := range storedTypes {
		out[kind] = StoredKind{Type: doc}
	}
	for kind, rule := range saveRules {
		out[kind] = StoredKind{storedTypes[kind], rule.everyCall != "", rule.times, rule.counts}
	}
	return out
}
