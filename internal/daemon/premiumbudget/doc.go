// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package premiumbudget measures what the held options cost against the
// premium budget and plans what to sell when it is exceeded: which lines
// count, in what order they are cut, how many contracts each, and the rows
// that propose it.
//
// internal-docs/design/budget-governor.md is the design.
//
// With basis declared_risk_capital, while the risk constitution's drawdown
// brake is engaged, long option premium is reduced to the share of declared
// risk capital the owner wrote into [buckets.budget_reduction]. With basis
// rulebook, it is reduced whenever the Rulebook's own limits are breached: a
// line above option_line_act_pct of NLV, or the book's premium at risk at or
// above rule 3's premium budget act level of the regime set in force, which
// is cut back to that set's watch level (rule 1's trim convention). Either
// way: per line first, then the total, in whole contracts, the line that
// relieves the most open Rulebook rules first, then the most time value, then
// the largest unrealised loss. Protection legs are
// never selected. Every row is a SELL that reduces or closes; in shadow mode
// the rows are listed and journaled and nothing can preview or submit them.
// The configured mode is the only switch: under basis rulebook the review
// state of the Rulebook policy file is advisory, named on the status and on
// every row.
//
// It measures and proposes; it refuses nothing. Whether an order for an
// option is refused is decided in the daemon, beside the order: the order
// gate that sizes a sale here is handed in, and the check that refuses a buy
// past the premium limits is not part of this package. Every cap and every
// percentage comes from the policies the caller passes. A budget that could
// not be measured has no figure, never a zero.
package premiumbudget
