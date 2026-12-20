// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package alerts turns daemon-authored alert state into redacted app inbox
// records and Web Push work. It owns app-side observation, durable-before-send
// dispatch ordering, and presentation; it does not evaluate risk policy or own
// daemon delivery authority.
//
// The app's private state.json is the only authority for the inbox, the
// unread cursor, the notification mode, delivery attempts, receipts and
// delivery health; the app never opens daemon.db. It maps the daemon's closed
// presentation code to fixed copy and never recomputes severity, escalation
// or recovery; producer text never enters a notification. A store failure,
// an invalid transition, an older snapshot, corrupt state or a full ledger
// fails closed, with no fallback path. One gap is not an invalid transition
// (2026-09-25 19:25 CEST): a new occurrence key without escalation closes the
// prior occurrence as unobserved_recovery.
//
// Conditions already active when a source first sets its baseline in a scope
// are cutover_existing and never pushed, and a scope change creates no
// delivery work. An occurrence is pushed only when its source has a baseline;
// it is open or a qualified escalation still in the snapshot; the mode allows
// its severity now and allowed it when first recorded; its own source row is
// covered, current and inside its deadline; and the target is active with no
// accepted receipt. An empty candidate list means clear only when the whole
// expected source set is complete and current. observe is always inbox-only,
// and raising the mode later does not arm an occurrence recorded while
// suppressed. A push-service acceptance proves transport only; a push is
// witnessed only by a device receipt. Unread current occurrences are never
// compacted away.
//
// Turn the mode to Off at once if the system pushes from stale or uncovered
// evidence, aliases account scopes, leaks private identity, duplicates an
// accepted receipt, loses lifecycle or unread state, or hides a failed
// target. Off stops new pushes and deletes nothing.
package alerts
