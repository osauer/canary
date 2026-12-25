// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package decisioncloses keeps the daily closes past decisions are judged on:
// EdgeCloses for Edge, ScorecardCloses for the decision scorecard.
//
// Each works out what it still needs, reads it within a budget and keeps what
// it has when a read fails, so a gap costs a score and never the review. The
// broker deletes an option's closes at expiry, so EdgeCloses reads them after
// every US close and never throws them away. The mandate's closes
// (mandatebook) promise more: a limit rests on them, so an answer with one
// invalid close is refused there as a whole.
//
// The daemon supplies the broker reads, the store and the log.
package decisioncloses
