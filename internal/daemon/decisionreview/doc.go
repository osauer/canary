// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package decisionreview prepares the reviews of past decisions: Edge, the
// decision scorecard and the level replay.
//
// EdgeCloses and ScorecardCloses hold the daily closes a decision is judged
// on. Each works out what it still needs, reads it within a budget and keeps
// what it has when a read fails. The broker deletes an option's closes at
// expiry, so EdgeCloses reads them after every US close and never throws them
// away. PopulateEdge and LevelLook turn an analysis into the reply a reader
// gets.
//
// It judges no decision itself: internal/edge and internal/scorecard do, and
// a figure that is missing there is missing here. The daemon supplies the
// broker reads, the store and the log.
package decisionreview
