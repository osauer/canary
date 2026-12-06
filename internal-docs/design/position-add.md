# Position additions

The position-add contract: how `canary add` sizes and reviews a stock
purchase, a protected stock entry or a long option. For anyone changing
`internal/risk/stock_add.go` (sizing), the daemon's Add code or Desk's Add
screen. State 2026-12-06 09:56 CET: built, checked at Canary 5ca14221.

## Contract

- Canary proves holding, cash and limits itself from a complete broker
  portfolio and the policies in force. No caller supplies a holding, a cash
  balance, a risk budget or a claim that an absent position means zero.
- `add plan`, `add search`, `add market` and `add call-plan` send no order.
  `add preview` prepares a signed stock BUY, LMT, DAY. Submission is the
  existing confirmation path; Add adds no broker access path. MCP `canary_add`
  calls only `add.plan`.
- `--max` is the maximum for this one invocation: no loop, no replenishment,
  no automatic submission. A watchlist entry or signal grants no authority.
- Price ceiling and currency are explicit. Add creates no FX trade.
- An oversized request is refused, never resized. An unknown maximum is never
  zero capacity. Missing evidence never creates capacity.
- The daemon recomputes capacity at preview and at submission. A smaller
  allowance refuses the reviewed quantity; a larger one never enlarges it.

## Limits and evidence

- Existing policy supplies the limits (owner, 2026-10-09 15:52 CEST). The
  risk, Rulebook and cash policies must be active and owner-reviewed, or the
  Add is held. The risk constitution's `[position_add]` table is an optional
  extra cap; nothing is written on install, and `admission_contract =
  "stock-entry-v1"` routes every long-stock increase through the same review.
  A table written without all three keys leaves the capital tier unapproved,
  which holds `--max` sizing. The code supplies no investment number.
- Capacity is the smallest whole-share allowance from the allocation caps, the
  per-order notional cap and spendable cash in the stock's currency: the lower
  of trade-date and settled cash, less open purchases with full fee bounds,
  the currency's float and the account reserve from the cash policy. Native
  cash is never pooled and buying power is never a cash budget. A missing
  reserve, float or conversion holds the add. The cash policy's
  `no_buy_while_borrowed` applies to an Add too; with borrowing allowed
  (below) only unknown cash still holds.
- Current and look-ahead margin headroom both keep the approved floor;
  simulated margin release is ignored.
- Each quantity needs its own accepted broker WhatIf (commission and margin
  before and after); none is reused for another quantity. `--max` claims
  `maximum_known` only after checking every larger quantity, else it holds
  with `add_search_incomplete`.
- Automatic sizing stays inside warning levels. An exact manual quantity may
  acknowledge advisory warnings with `--accept-add-warnings`, bound to the
  exact preview and journaled before transmission; missing evidence and hard
  funding, order and margin limits stay binding.
- A stock buy is not held by the option premium budget, and the net-exposure
  rule holds only an add that leaves net exposure further from zero (owner,
  2026-10-27 17:24 CET). A gap in the measurement never acquits.
- Borrowed currency (owner, 2026-11-23 06:15 CET: "yes, allow on borrowed
  currency"): with `[cash.sweep] buy_stock_on_borrowed_currency = true` a
  stated quantity may borrow in its own currency what the other currencies'
  free cash beyond the reserve covers, so no net margin loan arises. The plan
  warns with `add_borrowed_currency`. `--max` never borrows. Absent is false.
- Held government bonds leave the stock allocation only with exact broker
  identity and independent government-issuer evidence.
- Pending purchases consume cash and risk. An unacknowledged buy, uncertain
  inventory, an armed queued instruction, a pending non-stock order or a
  pending sale that is not a covered stop holds an Add. Working stops give
  no sizing credit and are not resized.
- A quantity off the broker's lot holds with `add_lot_size`; no exchange's lot
  is written into Canary. `add search` exists by owner request (2026-11-23
  06:26 CET: "typing 9988 should offer the HKD title").

## Protected stock entry

Owner, 2026-10-21: `--stop-price` mints a `protected-add` token. One
confirmation signs the BUY and a SELL STP GTC child for the added lot; there
is no default stop distance.

- Both orders are journaled before one send that is never retried.
- Coverage needs a full parent fill and a later working-child report with the
  exact terms. A partial fill, holdings alone or a send return prove nothing.
- An attached stop can only shrink. A full-position stop mandate conflicts
  with added-lot protection and needs explicit review.

## Options

- Horizons and delta bands live in the opportunity policy's `[add]` table
  (owner, 2026-10-30 06:56 CET; call caps by the owner 2026-10-22 20:34 CEST:
  "max 0.5 for 30 days, 0.4 for 60 and 120 days").
- The bands steer the suggestion and never refuse the owner's own pick; no
  order gate reads them (owner, 2026-11-30 19:03 CET, "Yes, build the ladder").
- A put is sized within the held shares not already covered. Unknown holdings
  or inventory make the room unavailable, never zero.
- A put on a Rulebook hedge symbol is index protection for the whole long
  book (owner, 2026-11-24 07:00 CET), sized within the room under the
  over-hedge line. Unmeasured: held to the option cap and the budget, refused
  if the cap is unknown. Past the line, or with no long book: refused.
- Every pick needs live exact quote and model evidence and passes the order
  gates. `add call-plan` sizes one exact contract and previews at most four
  candidate quantities.

## Not built

Short additions, bond orders, multi-leg orders, modifying an Add, scheduled or
unattended additions. A flip from short to long is refused. Held corporate
debt, unresolved non-stock instruments and an ambiguous stock identity hold
a stock Add. Currency leveling
proposes no repayment for a borrowed HKD or SGD balance.
