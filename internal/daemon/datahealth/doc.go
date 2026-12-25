// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package datahealth says how the daemon's data sources are doing: what each
// last delivered, whether that still holds, and which of them need attention.
//
// The Ledger keeps the last observation of every source and the transitions
// between them. A producer records what it saw when it read; nothing here
// reads a source. An observation ends with its own lifetime and with the
// broker session it was made in, and then the row reads unknown: a past
// success never stands for a present one. One instrument's failure stays with
// the instrument while its service answers others. The chronology survives a
// restart in daemon.db, and no entitlement or freshness is restored from it.
//
// Report ranks the rows, counts each cause once and serves them in pages of
// one immutable revision. Verdict turns the daemon's whole state into the one
// word canary status ends in.
package datahealth
