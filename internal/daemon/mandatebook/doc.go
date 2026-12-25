// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatebook is the held book as the mandate measures it: the
// positions as the evaluator's legs, what each line can still lose, the greeks
// and the premium at risk beside it, whose risk allocation a line draws on, and
// the words that state the verdict on all of it.
//
// A line that cannot be measured is named and leaves the verdict unknown;
// nothing here fills it with a zero. Whether an order may add to the book is
// decided in the daemon itself.
package mandatebook
