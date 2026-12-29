// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package corestore owns the daemon's authoritative SQLite state in daemon.db.
//
// The store exposes typed transactions for mutable state, append-only evidence,
// broker-scoped order safety, retained observations, and statement projections.
// Every durable mutation advances a monotonic authority head. Opening,
// inspection, backup, and upgrade paths validate schema, integrity, content
// hashes, and any caller-supplied rollback floor; they never repair or recreate
// an existing authority after a validation failure.
//
// Store serializes mutations internally. Callers never receive the underlying
// SQL handle and must use the combined operations when state and evidence need
// to become visible atomically.
//
// A state document is written through [Store.SaveStateDocument]. When a save
// reaches the disk is declared once for each stored kind, in save_rules.go, and
// is never a caller's own decision.
//
// The observation ledger is the audit record: how far back the desk can prove
// its decisions is the owner's policy, not a disk-space fix. Derived data that
// IBKR re-serves on request, such as the contract cache, is saved as current
// state only and never appended to the ledger. Four things must not be done:
//
//   - Do not add general retention or expiry to the observation ledger.
//   - Do not weaken the startup integrity check (quick_check,
//     foreign_key_check, checkApplicationHashes); a slow check means the file
//     is too large, not that the check is too strict.
//   - Do not drop the observations_no_delete trigger outside a migration.
//     [Open] validates the live schema against the migration manifest and
//     refuses a hand-altered database.
//   - Delete ledger rows only through a migration whose destructiveApproval
//     names the exact statements, the reason and, in removes, what leaves.
package corestore
