// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package cashplan plans what each currency's idle cash should do: from the
// cash the broker reports, through what is settled, committed and kept, to the
// one bill a currency should buy or the held one it should sell, and how much
// (internal-docs/design/cash-sweep.md).
//
// Per currency, in that currency: cash is the lower of trade-date and settled
// cash, committed is what working, staged and queued buys hold, and free is
// cash less both the commitments and what is kept. It never converts. An input
// that cannot be read is never zero: the currency then says which one is
// missing, and plans nothing.
//
// A Plan is a figure, not a request. The daemon turns it into a proposal, and
// every check of the order stands there. The order's preview takes two facts
// from here, which bill a broker's line is and when it matures
// (GermanCandidate, HeldMaturity), and compares them with the reviewed terms
// itself. Neither fact reads the policy or a plan.
package cashplan
