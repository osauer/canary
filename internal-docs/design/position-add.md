# Position additions

`canary add` plans a position addition: a stock purchase, a protected stock
entry (a buy with a stop attached) or a long option. Canary works out how
much it may buy from the broker's own data and the policies in force, and
reviews the order. Add sends nothing itself: submission goes through the
existing confirmation path.

The sizing code is `internal/risk/stock_add.go`. The contract also covers the
daemon's Add code and Desk's Add screen.

## Contract

- Canary proves the holding, the cash and the limits itself, from a complete
  broker portfolio and the policies in force. No caller supplies a holding, a
  cash balance, a risk budget, or a claim that an absent position means zero.
- `add plan`, `add search`, `add market` and `add call-plan` send no order.
- `add preview` prepares a signed day limit order to buy the stock (BUY,
  LMT, DAY). Submission goes through the existing confirmation path; Add
  adds no broker access path.
- MCP `canary_add` calls only `add.plan`.
- `--max` is the maximum for this one invocation. It does not loop, does not
  replenish and does not submit automatically.
- A watchlist entry or a signal grants no authority.
- The price ceiling and the currency are explicit. Add creates no FX trade.
- An oversized request is refused, never resized.
- An unknown maximum is reported as unknown, never as zero capacity. Missing
  evidence never creates capacity.
- The daemon recomputes capacity at preview and again at submission. A
  smaller allowance refuses the reviewed quantity. A larger one never
  enlarges it.

## Limits and evidence

### Policies

The limits come from existing policy, and the code supplies no investment
number. The risk, Rulebook and cash policies must be active and
owner-reviewed, or the Add is held.

The risk constitution's `[position_add]` table is an optional extra cap.
Nothing is written on install. It has three keys: `admission_contract`,
`max_stock_pct_nlv` and `max_underlying_stock_pct_nlv` (NLV is the account's
net liquidation value). A table written without all three leaves the
constitution's capital tier unapproved
([risk policy guide](../../docs/understand/risk-policy.md)), and that
holds `--max` sizing. With `admission_contract = "stock-entry-v1"`, every
long-stock increase goes through this same review.

### Capacity and cash

Capacity is the smallest whole-share allowance from three limits:

- the allocation caps;
- the per-order notional cap;
- spendable cash in the stock's currency.

Spendable cash is the lower of trade-date and settled cash, less three
things:

- open purchases, with their full fee bounds;
- the currency's float, the settlement cash it keeps (`keep_cash`, see
  [cash-sweep.md](cash-sweep.md));
- the account reserve from the cash policy.

Further rules on cash:

- Native cash is never pooled, and buying power is never a cash budget.
- A missing reserve, float or conversion holds the add.
- The cash policy's `no_buy_while_borrowed` applies to an Add too. With
  borrowing allowed (see Borrowed currency below), only unknown cash still
  holds.
- Current and look-ahead margin headroom must both keep the approved floor.
  Simulated margin release is ignored.

### Broker evidence and warnings

- Each quantity needs its own accepted broker WhatIf (the broker's what-if
  preview of the order), showing commission and margin before and after. A
  WhatIf is never reused for another quantity.
- `--max` claims `maximum_known` only after checking every larger quantity.
  Otherwise it holds with `add_search_incomplete`.
- Automatic sizing stays inside warning levels.
- An exact manual quantity may acknowledge advisory warnings with
  `--accept-add-warnings`. The acknowledgement is bound to the exact
  preview and journaled before transmission. Missing evidence and the hard
  funding, order and margin limits stay binding.
- The option premium budget does not hold a stock buy.
- The net-exposure rule holds only an add that leaves net exposure further
  from zero. A gap in the measurement never clears the add.

### Borrowed currency

With `[cash.sweep] buy_stock_on_borrowed_currency = true`, a stated quantity
may borrow in its own currency up to what the other currencies' free cash
beyond the reserve covers. No net margin loan arises. The plan warns with
`add_borrowed_currency`. `--max` never borrows. An absent key is false.

### Other holdings, pending orders and lots

- Held government bonds leave the stock allocation only with exact broker
  identity and independent government-issuer evidence.
- Pending purchases consume cash and risk.
- Any of these holds an Add: an unacknowledged buy, uncertain inventory, an
  armed queued instruction, a pending non-stock order, or a pending sale that
  is not a covered stop.
- Working stops give no sizing credit and are not resized.
- A quantity off the broker's lot holds with `add_lot_size`. No exchange's
  lot is written into Canary.
- `add search` resolves a bare exchange code to its listings: typing the Hong
  Kong code 9988 offers the HKD-listed stock.

## Protected stock entry

A protected entry buys stock with a stop attached. `--stop-price` mints a
`protected-add` token. One confirmation signs the BUY and a SELL STP GTC child
for the added lot. There is no default stop distance.

- Both orders are journaled before one send, and that send is never retried.
- The lot counts as covered only after a full parent fill and a later
  working-child report with the exact terms. A partial fill, holdings alone or
  a send return prove nothing.
- An attached stop can only shrink.
- When the broker refuses the stop and never acknowledged the entry, Canary
  cancels the entry. That cancel is sent at most once; one that provably never
  left is sent again.
- A daemon stop waits until that cancel has left, at most 3 seconds. After a
  restart Canary cannot withdraw the entry: the broker reports no untransmitted
  order, so nothing proves that the order ID is the entry's. The record then
  says that the entry may still stand in TWS without its stop. The reconcile
  sweep leaves it open; it closes with the end of its trading day.
- The record says "withdrawn" only when Canary's cancel left.
- A full-position stop mandate (a queued `full_position` stock stop, see
  [queued-authorisations.md](queued-authorisations.md), "Owner orders
  (version 2)") conflicts with the stop protecting the added lot, and needs
  explicit review.

## Options

- Horizons and delta bands live in the opportunity policy's `[add]` table.
  The call delta caps are at most 0.5 for 30 days, and 0.4 for 60 and
  120 days.
- The bands steer the suggestion. They never refuse the owner's own pick, and
  no order gate reads them.
- A put is sized within the held shares not already covered. Unknown holdings
  or inventory make that room unavailable, never zero.
- A put on a Rulebook hedge symbol is index protection for the whole long
  book. It is sized within the room under the over-hedge line.
  - When that room cannot be measured, it is held to the option cap and the
    budget, and refused if the cap is unknown.
  - Past the line, or with no long book: it is refused.
- Every pick needs live, exact quote and model evidence, and passes the order
  gates.
- `add call-plan` sizes one exact contract and previews at most four
  candidate quantities.

## Not built

These are not built: short additions, bond orders, multi-leg orders,
modifying an Add, and scheduled or unattended additions. Related limits on
what Add does today:

- A flip from short to long is refused.
- Held corporate debt, unresolved non-stock instruments and an ambiguous stock
  identity hold a stock Add.

Also not built: currency leveling proposes no repayment for a borrowed HKD
or SGD balance.
