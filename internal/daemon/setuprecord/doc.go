// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package setuprecord is the memory of the setup evaluations (internal/setups
// judges, this part remembers): the bars a judgement was read from, how much
// of each session was judged, and what the fills that followed were worth.
//
//   - Bars keeps each contract's baseline sessions and its current session, so
//     that a bar is asked of the broker once however many readers want it. It
//     is disposable: a restart discards it.
//   - Coverage counts the live evaluations per contract and session with the
//     history requests they cost. One background writer stores them.
//   - Markouts holds, for every fill of an order Canary placed, what a
//     displayed quote said it was worth 30 regular-session minutes later and at
//     the next close. A target whose quote falls short is missing with the
//     first failing reason, never a zero, a midpoint or a later quote.
//
// The daemon resolves the contract, hands in the broker read and takes the
// markout quotes.
package setuprecord
