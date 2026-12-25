// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatebook holds the book to the mandate: how much it may lose.
//
// Legs turns the held positions into the evaluator's legs, with what each line
// can still lose, the greeks beside it and the risk allocation it draws on. A
// line that cannot be measured is named and leaves the verdict unknown; nothing
// here fills it with a zero.
//
// OrderLeg and StrategyLegs price an order as legs of the same book, so one
// evaluation measures it with the order in it; LongOptionBound bounds an option
// that cannot be priced. They say what the book would lose. Whether an order may
// add to it is decided in the daemon itself, and nothing here reads a broker.
package mandatebook
