// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package fillquotes keeps what the market showed at each fill, so that the
// half-spread an execution paid is measured instead of estimated.
//
// Store holds the retained fills, the fills waiting for their quote and the
// last answer to the executions poll, under one lock. Costs folds the fills
// into the report reporting.costs serves; the scorecard looks one up by its
// execution id. The daemon reads the quotes and asks the broker.
//
//   - Preview and send events carry the preview's exact-contract quote in the
//     journal field quote. The send path makes no broker read.
//   - Each fill gets one fresh quote off the callback path, with the gap to
//     the execution time and the FX rate to base, stored once per exec_id. A
//     quote that cannot be read is stored as unavailable with its reason; the
//     fill is retained either way and nothing is back-dated.
//   - Capture changes no gate, token or journaling of the order path.
//   - The executions poll answers go to the asking request and never to the
//     order lifecycle handlers, so the poll cannot create journal rows.
//     Backfilled executions carry seen: backfill and no quote: they count in
//     the record, never in a cost.
//   - An execution with Canary's client id is source canary; any other is
//     source broker. Visibility is proven, not assumed: all_clients only once
//     an execution from another client id has been seen for the same account,
//     mode and client id, otherwise own_orders_unproven.
//   - Canary never changes TWS configuration. The Master API client ID that
//     widens visibility is the owner's to set; once set, live execDetails for
//     orders Canary did not place reach the lifecycle handler, which journals
//     them as orphan status-updated rows. Decide that pass-through first.
//   - Half-spread paid is (fill - mid) x side sign x quantity x multiplier,
//     BUY +1 and SELL -1, positive a cost. The multiplier is 1 for stocks and
//     currency pairs, the contract's for options and futures, 0.01 for bonds;
//     an option without one is unknown. A fill without an FX rate is shown in
//     the contract currency and counted unconverted. Coverage is fills with a
//     usable two-sided quote over all fills.
//   - The quote is IBKR's displayed top of book read seconds after the fill:
//     it measures spread cost, not implementation shortfall. Commissions are
//     not in the report. The report names no account, and disabling trading
//     never removes retained fills.
package fillquotes
