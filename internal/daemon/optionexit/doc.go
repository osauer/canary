// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package optionexit decides what a held option is for and when it should be
// sold: which legs belong together, what each protects, on what evidence, and
// the exit row one leg or one combination then needs. Exercise is one of the
// ways out: ExerciseOpportunity says when it is worth more than the bid.
//
// It works on the positions, the policy and quotes it is handed. Reading the
// broker for them, and every check beside a preview or a send, stay in the
// daemon.
package optionexit
