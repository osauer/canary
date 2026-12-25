// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package reconcile compares the broker's statements with the declared
// capital ledger and the runtime book.
//
// Everything here is arithmetic on evidence the daemon hands in. The result
// is deterministic: the same statements, events and policy give the same
// report and the same report id. A pairing that could be read two ways is an
// exception, never a best guess, and a comparison with a missing input names
// the input instead of giving a figure.
//
// The rules are in internal-docs/design/post-trade-truth.md.
package reconcile
