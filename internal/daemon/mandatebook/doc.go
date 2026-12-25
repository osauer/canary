// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatebook holds the book to the mandate: how much it may lose.
//
// Legs turns the held positions into the evaluator's legs, with what each line
// can still lose, the greeks beside it and the risk allocation it draws on.
// CloseStore keeps the daily closes the verdict is judged on. The charts serve
// what they have and label the gaps; a verdict must refuse a series whose
// contract is not proven or that lacks a completed session, so CloseStore says
// whose a series is, how fresh it is and when a read is due. SizeBatch sizes the
// cut that brings the loss measure back inside its room.
//
// A line that cannot be measured is named and leaves the verdict unknown;
// nothing here fills it with a zero. It reads no broker and builds no order:
// whether an order may add to the book, and whether and when a cut is offered,
// is decided in the daemon itself.
package mandatebook
