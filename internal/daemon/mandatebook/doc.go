// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatebook holds the book to the mandate: how much it may lose.
//
// Legs turns the held positions into the evaluator's legs, with what each line
// can still lose, the greeks beside it and the risk allocation it draws on. A
// line that cannot be measured is named and leaves the verdict unknown; nothing
// here fills it with a zero.
//
// It reads no broker and builds no order: whether an order may add to the book
// is decided in the daemon itself.
package mandatebook
