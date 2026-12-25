// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package bondfacts works out what a held bill or bond is worth to its holder
// (internal-docs/design/bond-orders.md).
//
// Per classified line, in the line's currency: the price it trades at (the
// quote's bid, else the broker's mark) and its yield on a named basis; the
// yield's change since the prior close; what 25 bp either way would do to the
// position; what it pays at maturity; and its clean gain since purchase split
// into carry, rates and spread. Per line in the account's base: its duration
// and the loss on a one-point rise.
//
// Everything is computed here from broker prices, Canary's order journal, the
// issuer's evidence and, for the spread, a benchmark bill's quote and the daily
// yields kept in YieldRecords; nothing is read as zero. A read never waits on
// the gateway: quotes and lookups it lacks are requested detached and the next
// read carries them. It measures only: nothing here warns, blocks or changes a
// verdict.
package bondfacts
