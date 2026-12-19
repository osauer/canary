// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandate evaluates the owner's mandate risk budget
// (internal-docs/design/mandate-risk-budget.md): the loss measure, premium
// at risk on every bought option plus the cash loss to every armed share
// stop, against the loss the mandate still allows (the headline); and
// ex-ante portfolio volatility by historical simulation with
// full revaluation of every leg, named gap and index stresses, which sizes
// the sleeve allocations and reports the daily swing.
//
// Only the daemon evaluates: it gathers positions, equity and its
// decision-grade daily closes, calls Evaluate and serves the result as
// MethodMandateRisk. Readers fetch the daemon's verdict and never compute
// one, so a reader built at an older version cannot disagree with the
// installed daemon. The package holds no runtime state and performs no I/O.
package mandate
