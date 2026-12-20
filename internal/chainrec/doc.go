// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package chainrec records a daily option-chain snapshot for research: one
// row per contract per run, with quotes, model greeks and open interest, so
// the desk owns its own options panel instead of buying one.
//
// The package is broker-agnostic. The daemon supplies a [Broker] adapter over
// the gateway connector; selection, scheduling, pacing and persistence live
// here and are tested against fakes.
//
// The recorder is a reader. It never prepares, previews or sends an order,
// and no setting, schedule or row can reach an order path. It needs no switch
// to run (owner decision 2026-10-18 09:01 CEST): it records what holdings and
// registered strategies declare, so with nothing declared and no option held
// a due session creates no file and sends nothing. The setting
// chains.recorder.enabled is the owner's off switch (unset runs, false
// stops); chains.recorder.symbols adds research names and any origin may
// change it. Every other number is the fixed plan in this package's
// constants.
//
// The contract of a run:
//
//   - Underlyings are held USD option underlyings, then declared chains, then
//     the research list, at most [MaxSymbols]; the rest are recorded as
//     skipped. Expiries are the two nearest standard monthlies and the
//     nearest weekly, never one on the run's own session date.
//   - Every selected contract gets exactly one row, whatever happened to it.
//     A missing value is unobserved, never zero: an empty cell is not a bid
//     of 0.
//   - The close is the deadline. A session is recorded at most once and never
//     retried; an early stop reads partial or interrupted.
//   - option-chains.db sits beside daemon.db as a separate file, so the panel
//     never enlarges, backs up with or slows an upgrade of the authority
//     store. Every table is append-only by trigger; retention is unlimited.
//   - Reads never create the store. There is no MCP tool: the panel is
//     research data for the owner, not a model input.
//
// The recorder shares the daemon's one gateway connection with the live
// display, protection and order entry, and is built to lose to them: few
// lines, each held briefly, a reserve of free lines it never touches, the
// background pacing lane, a doubling pause on pacing signals, a stop on a
// lost connection, no contract requested twice, and far strikes dropped
// first. Each contract uses a short streaming line because IBKR refuses the
// open-interest tick on snapshot requests (error 321).
package chainrec
