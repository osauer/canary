// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ruleresult answers questions about a rulebook that has been
// evaluated: which breached rules an order draft would make worse, and what
// the result says of one symbol. It also copies a result with all its rows, so
// that no reader can change the one held.
//
// PreviewWarnings is advice on an order preview. It evaluates no rule again
// and never decides whether an order may be sent.
package ruleresult
