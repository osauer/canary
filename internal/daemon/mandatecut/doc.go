// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatecut sizes the mandate's forced reduction: which held lines go,
// how many units of each and in what order, until the loss measure is back
// inside its room. It measures every step with the evaluator the verdict came
// from. It builds no order and sends none; the daemon decides whether and when
// a cut is offered.
package mandatecut
