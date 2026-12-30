# Order staging

Staging lets Canary prepare an order without sending it. Canary writes one
reviewed order into TWS (Trader Workstation, IBKR's desktop trading
application) with the transmit flag off, and it sits there as an
untransmitted line until a person presses Transmit or deletes it. Canary
stages in TWS; a person transmits there.

Staging is part of the standard build and starts switched on. The CLI and
MCP each have a switch to turn it off and on. Two caps in the policy file
limit it: at most 5 orders waiting, and at most 20 a day. The account tie,
which binds staging to one account, is set once, at first use (below, "The
switch and the account tie").

An assistant (an AI model working through Canary's MCP tools or CLI) may
stage option orders. Each order is a limit order for the day, for one option
contract, bought or sold, or for a roll: a held long option moved to a later
expiry as one order. Every existing gate applies unchanged, with two
exceptions: a buy that restores what a staged sale sold the same day (below,
"What a buy-back is exempt from"), and the drawdown brake for a roll (below,
"What bounds a roll"). A sale that opens a short (sell-to-open) is allowed
only where the policy allows it. Spreads are planned, not built.

A few rules hold throughout:

- Only a person at a terminal moves the account tie.
- Reviewing an order, the check that comes before staging, never sets the
  account tie.
- Only one order per underlying waits at a time. The underlying is the
  stock, or an option's underlying, in one currency.
- A person can clear the count of waiting orders with `staging.clear`
  (below, "Caps").

The feature is the daemon's `order.stage`, `staging.status` and
`staging.set`, the stage-only sender, and the two MCP staging tools. The
code is in `pkg/ibkr/stage_order.go`, `internal/daemon/order_staging.go`,
`internal/daemon/order_staging_store.go`, `internal/daemon/optionroll`,
`internal/cli/staging.go`, `internal/cli/staging_roll.go` and
`internal/mcp/staging.go`. The premium count is `addStagedOptionPremium` in
`internal/daemon/mandate_options_gate.go`.

## Contract

### What can be staged

- **Nothing transmits.** The staging sender builds its order with an encoder
  that never sets `transmit` (Order.proto field 66) or `whatIf` (field 65).
  Before the frame is written, `requireHeldPlaceOrderFrame` refuses one that
  carries either flag. The sender is `StageOrderForSessionGuarded`, and it
  always takes a fresh order ID.
- **Every build serves it.** `order.stage` is not behind the `trading` build
  tag. In a standard build it is the only write to the broker.
- **Three shapes.** A staged order is a stock or ETF (`STK`), one option
  contract (`OPT`), or a roll (`BAG`, below). A stock or an option may be
  bought or sold. It must be `LMT` with an explicit price, `DAY`, for regular
  hours, and standing alone. Staging refuses:
  - every combination (`BAG`) that is not a roll;
  - trail, attached stop, entry link and strategy group;
  - bond, FX and futures;
  - adaptive priority and a one-cancels-all (OCA) group;
  - a price Canary picks (a bounded or allowance limit);
  - orders outside regular hours.

  The shape is checked at three points. The request rule refuses another
  `sec_type`, and an option without expiry, strike and right, before any
  broker work. The reviewed draft, which the review's single-use token signs
  (below, "Its own token scope"), must name one exactly resolved option:
  contract ID, `YYYYMMDD` expiry, strike, right and multiplier. The sender
  checks the same on the contract it is handed. It refuses a combo leg on
  anything but a roll, and a limit that is not positive.
- **A roll.** One two-leg combination sells an option the book holds long and
  buys an option of a later expiry on the same underlying. Both are calls or
  both are puts, in US dollars, with 100 shares a contract; the strike may
  differ. One is bought for each one sold, at most as many as are held. The
  limit is the net price paid per share and is above zero. A roll at zero or
  for a credit is not this order: the person places it in TWS. A roll is for
  staging only, and Canary never starts one itself.

  It is its own order kind. The request carries `roll` (the two contracts)
  and `sec_type` `BAG`; the signed draft carries `roll` with both resolved
  legs and no strategy group. Its position effect is `roll`, assigned and
  never computed. A strategy's effect is read from its units before and
  after, and a roll read that way would look like a reduction and pass the
  brake unconditionally. `validateRollRequest`, `optionroll.ValidateDraft` and
  `stagedRollContract` hold the shape at the request, the reviewed draft and
  the sender. Each leg must have a guaranteed combination route
  (`guaranteedUSOptionComboLeg`), which does not depend on the expiries.

  On the wire it is a `BUY` of a `BAG` with two combo legs of ratio 1
  (`SELL` the held contract, `BUY` the later one), each on `SMART`, at the
  net limit. The order's `openClose` is `O`, as on every order Canary sends
  that adds, and the legs carry none, which IBKR's client reads as the same
  as the parent. That marking is an assumption for an order that closes one
  leg and opens the other: IBKR documents `openClose` for institutional
  orders only and its client leaves it empty by default, and a mark on a leg
  can draw TWS error 10123. Each leg also carries `exemptCode` -1, the
  client's own default.
- **A buy-back of a staged sale.** An option buy may name the staged sale it
  replaces: `--replaces ORDER_REF`, or `replaces` on the MCP tool. It buys
  back, on the same trading day, contracts that sale sold, for example to
  realise a loss and stay invested. Canary never starts one itself. It is
  for staging only: a review for a placed order that names a sale is
  refused, and so is a sale or a stock order that does. The conditions and
  what the order is then exempt from are below ("What a buy-back is exempt
  from").
- **Tick size.** An explicit limit is rounded to four decimals
  (`previewLimitPrice`). It is never checked against the contract's price
  increment, for a staged option as for a placed one. Canary needs no rule
  of its own: the broker's WhatIf (IBKR's check that reports an order's
  commission and margin effect without placing it) refuses an off-increment
  limit at review (code 110), so nothing is staged. The reviewed draft
  carries the contract's `min_tick`, but no check reads it.

### What bounds a staged order

- **What bounds a staged option.** The limits are:
  - `[order_limits].max_option_contracts` per order;
  - the notional cap, at contracts x limit x multiplier;
  - with a `[mandate]`, the premium limits per name and for the book, which
    count the premium of every staged option buy still waiting (below);
  - `allow_option_sell_to_open` (default false), which decides a sale that
    opens a short, as for a placed order;
  - the cover rule on a sold call;
  - the broker's WhatIf;
  - the two staging caps;
  - one waiting order per underlying;
  - the person's Transmit.

  The worst case under the default policy:
  - Up to five waiting option buys, each at most the contract cap and the
    notional cap. The premium budget bounds their premium together, and
    premium is the most a bought option loses.
  - Under stock-entry admission, up to five waiting stock buys. The next Add
    counts their cost, shares and commission bounds together.
  - A person who transmits a line after its 24 hours, or after
    `staging clear`, transmits premium the count no longer holds (below).

  Without a `[mandate]` there are no premium limits, for a placed option buy
  as for a staged one.
- **What bounds a roll.** Its size for every money limit is the net price
  paid: contracts x 100 x the net limit, never the sum of the two options'
  values. One check is waived: a roll that fits the notional cap in force
  passes the drawdown brake (`stagedRollPasses`), latched or shown stale. It
  keeps a position the book already has, and what it can add is capped. The
  review then carries the warning `roll_passes_brake`.

  Everything else applies. The notional cap and `max_option_contracts` (per
  leg) always do. `riskAddingOrder` counts a roll as adding risk, and the
  mandate judges it as an option purchase of the net price: its maximum loss
  and premium limits refuse it as they refuse any purchase. The freeze, the
  account and client pins, the WhatIf, the staging caps and one waiting order
  per underlying are unchanged.

  Rolls are judged one by one and never summed over a day. A day's total is
  bounded by the mandate's premium limits where a `[mandate]` is active, and
  by the staging caps: at most `max_staged_waiting` waiting and
  `max_staged_per_day` a day, each within the notional cap. Without a
  `[mandate]` the worst case under a latched brake is therefore
  `max_staged_per_day` rolls of the notional cap each, on positions held.

  `judgeStagedRoll` reads the evidence at the review, at admission and in the
  wire guard:
  - The book holds the option to sell long, in at least the quantity, and is
    not short the option to buy. The broker's own positions report, asked for
    at the review and at admission, agrees.
  - Neither position changed since the review.
  - No other order on either contract works at the broker or waits staged. A
    combination on the name whose legs are unknown counts as one.

  Every input fails closed. A position, a report or an open-order list that
  is missing, unreadable or does not agree refuses the order (blocker
  `roll_refused`), as does an unreadable staging record. A roll is never
  judged as another kind of order instead.

  The cover rule needs no exemption: it counts a long option as cover for a
  sold one that expires no later, so the later option covers what the earlier
  one did. A roll of a put is judged as adding risk even where a plain put
  purchase would pass as a hedge.
- **What a buy-back is exempt from.** Sale and buy-back together leave the
  position as it was, so a buy that qualifies passes three checks that would
  judge it as a fresh addition: the drawdown brake (`riskPolicyBrakeFor`),
  and `max_option_contracts` and the notional cap in force
  (`buyBackOrderCaps`). Nothing else is waived. The mandate's holds and
  premium limits, the check that positions agree with fills, the freeze, the
  account and client pins, the WhatIf, the staging caps and one waiting order
  per underlying all apply.
  `riskAddingOrder` still counts it as adding risk, because the mandate's
  gates ask it too.

  What bounds a buy-back is the quantity the named sale filled, once; the
  broker's WhatIf; and the person's Transmit, beside the mandate's premium
  limits where a `[mandate]` is active. The worst case is a limit price far
  above the market: with the notional cap waived, no limit of Canary's own
  bounds the price of a buy-back without a `[mandate]`. The review states the
  total premium, and the person sees the limit in TWS before transmitting.

  The request gives the sale's reference and nothing else.
  `judgeStagedBuyBack` derives the rest, at the review, at admission and in
  the wire guard. All of these must hold:
  - The reference names a staged sale of an option, recorded for this
    account and mode, staged on the same US trading date.
  - The buy is for the same contract ID.
  - The sale has ended: it neither waits nor works.
  - Its filled quantity is established. It is the sum of the executions the
    order journal holds under the reference, and the broker's cumulative
    count must equal it. The record's state `filled` is not evidence of a
    quantity: the broker reports a sale reduced in TWS as filled too.
  - The position is the position before the sale, less what it filled, plus
    what earlier buy-backs of it filled. The broker's own positions report,
    asked for at the review and at admission, agrees.
  - No other buy of the contract works at the broker or waits staged. A
    combination on the name whose legs are unknown counts as one.
  - The quantity is at most what the sale filled less what earlier buy-backs
    of it took. An earlier one the broker reported cancelled or refused took
    what it filled. Any other took its whole quantity, one a person cleared
    with `staging.clear` included.

  Every input fails closed. When one is missing, unreadable or does not
  agree, the order is refused with the reason, at the review (blocker
  `buy_back_refused`), at admission and at the wire. It is never judged as
  an ordinary addition instead, even where every other limit would admit
  it: that could leave a larger position than before the sale, and nobody is
  there to acknowledge a warning. A buy without a sale reference is
  unaffected. Canary judges nothing after the line is written: what the
  person transmits later works as staged.

  Two consequences: after a buy-back of part of a sale, a sale of the same
  contract staged later moves the position, and the first sale can be
  replaced again only once that later one has been bought back. And with a
  `[mandate]`, premium at risk counts a held option at the higher of the
  price paid and today's value. A buy-back at a lower price resets the price
  paid, so the premium limits then count less for the position than before
  the sale.
- **Its own token scope.** A review asked with `stage` mints a token of
  scope `stage`. No placing path accepts it, and a placing token cannot
  stage. One review stages once; a replay is refused.
- **The preview's checks.** The review is `order.preview`, and it comes
  before staging. It checks the account and client pins, `[order_limits]`,
  the mandate and the broker's WhatIf. Staging then passes the same checks
  as a placed order, without the blocker that asks for a placing build (one
  built with the `trading` tag):
  - the same authorisation;
  - the risk binding, which re-checks the signed review against the
    current broker session and controls;
  - the wire guard, the last check before the order is written to the
    socket.

  In addition:
  - The freeze refuses staging.
  - A buy whose Add review carries warnings is refused, because a staged
    order has nobody to acknowledge them. (Add is Canary's planner for a
    position addition, [position-add.md](position-add.md).)
  - Under stock-entry admission (`position_add.admission_contract`), the
    risk binding admits a staged stock buy's Add under the `stage` scope, as
    it does under the placing scopes.
- **Undeclared capital warns.** On a policy that declares no risk capital,
  the drawdown brake refuses a risk-adding order. A staged risk-adding order
  gets the warning `capital_not_declared` instead of that refusal. This
  holds at the review, at admission (the re-check when the reviewed order
  comes back to be staged or placed) and at the final send check
  (`riskPolicyBrakeFor`).
  - A placed order is refused as before.
  - With capital declared, a latched or breached brake and stale or missing
    evidence refuse a staged order too.
  - A latched brake refuses whatever the policy declares. (A latch holds
    the brake on until it is released; see the drawdown ladder in
    [risk-policy.md](risk-policy.md).)

  Without declared capital, a staged buy is still bounded by the order
  limits, the two staging caps, one waiting order per underlying, the
  broker's WhatIf and the person's Transmit.
- **TWS only.** IB Gateway has no order window to transmit from. Staging
  through it is refused, and so is staging through OpenD. Gateway is
  recognised by its ports 4001 and 4002 only. TWS must have `Read-Only API`
  off, or it accepts no order. When the session's settings show it on,
  review and staging are refused, and the refusal names the setting.

### Waiting orders

- **One order per underlying waits.** A waiting order is in neither the
  broker's reports nor an open journal row. So the checks that look at the
  rest of the book judge each order alone: position effect (whether an
  order opens or closes a position), the cover rule and the WhatIf. For
  that reason, while one order waits, a second order on the same symbol
  and currency is refused, at review and at staging. The symbol is the
  stock or an option's underlying, so another option on the name is refused
  just as the stock is. Whether an order opens or closes is read
  from the position. Without this rule, a call sold against shares that a
  waiting sale will sell would read as covered. The refusal names what
  waits, for example "AAA 2030-01-18 100 C (BUY 1)".

  The key is this account's. An order staged on another account blocks
  nothing here. (This happens when one daemon, keeping the same stored
  state, switched between a paper and a live session.) `waitingFor`
  filters by the broker scope's account, as `waitingStagedOrders` does.
  Symbol and currency stay the key. Two listings in different currencies
  are different contracts, and the cover rule counts a pending sold call by
  its symbol whatever the currency.

  The two caps count by account too (`counts`). An order staged on another
  account counts against neither cap. When TWS names no single account, the
  caps count every recorded order. Orders a person
  or an assistant places are judged against the key too (below, "Position
  effect").
- **What a waiting staged order counts against.** One helper,
  `waitingStagedOrders` (`order_staging_store.go`), yields the staged orders
  that wait in TWS and that no other reader sees. It yields an order only
  when:
  - it is `waiting`, inside the 24-hour window;
  - it is for the book's account;
  - it is not the order being judged;
  - neither the broker's open orders nor an open journal row already lists
    it by its reference.

  Three readers use it, at review and again at admission under the
  broker-write lock (admission is the re-check when the reviewed order
  comes back to be staged or placed):
  - The premium limits (below). A roll counts its net price paid.
  - Stock-entry admission (`stockAddEvidence`). A waiting buy commits its
    cost and commission bound as cash and margin headroom, and its shares
    count in the book and in `max_stock_pct_nlv`. A waiting sale or option
    holds the Add, as a working one does (`cashplan.StagedCommitments`,
    `stagedOrderEvents`).
  - The protective-put cover (`pendingPutCover`). A waiting put buy uses
    cover, and a waiting share sale removes it.

  Stock-entry admission and the cash sweep's own plan share
  `commitmentsWithStaged`. Waiting buys commit their cost and commission
  bound per currency. Transmitted ones are valued once, from the record's
  bound. An unreadable record leaves commitments unknown, so the sweep holds
  and gives its reason.

  The cover rule counts pending sold calls (below). The exit inventories do
  not read the record. The volatility gate (`mandateOrderBook`) counts no
  working order either, so a waiting order is no worse there.
- **Waiting option buys are committed premium.** `mandatePendingPremium`
  counts broker working orders, open journal rows, and every staged record
  that reads `waiting` inside the 24-hour window for the book's account.
  Each counts as quantity x multiplier x limit in base currency, converted
  at the gate's own FX rates. A missing rate refuses the option buy being
  judged. This holds for a placed and a staged review alike, and at the
  final send check.
  - The order being judged never counts itself. It is in the record before
    its frame.
  - An order the broker or the journal already lists by its reference is
    counted there, once.
  - An unreadable record leaves the waiting premium unknown. While that
    lasts an option buy is refused, because the premium gate fails closed.
    Nothing else changes.
- **A transmitted staged buy.** Once a person transmits a staged buy,
  stock-entry admission counts the working buy from its staging record's
  commission bound (`fee_upper`). It counts the buy's remainder at its limit
  plus the whole bound, once. It matches the buy as the lifecycle follows
  it, by order ID, client, account and reference. A transmitted record
  without a bound (from an earlier build, or after a rollback) holds the Add
  until the buy fills or ends, as a working buy of unknown fee does
  (`transmittedStagedBuys`).

### Order IDs

- **No later order takes a staged ID.** It is unproven whether TWS counts
  an untransmitted order in `nextValidId`. So whenever the daemon builds a
  connector, it raises the connector's order-ID floor above every recorded
  staged order, whatever its age. With an unreadable record the floor is
  unknown, and staging is refused.
- **A staged ID is not a placed ID.** The sender does not record the order
  ID in `placedOrderIDs`. The change paths trust placed IDs without the
  broker's report, and a second `placeOrder` on a staged ID is what would
  transmit the held line.

## Position effect

While a staged order waits on an underlying, an order a person or an
assistant starts by a command is refused on that underlying (code
`staged_order_waiting`). The check is `handPlacedStagedRefusal`. It runs in
`previewOrder` and again in `bindPreviewOrderRiskAuthority`, so an order
staged between review and send is caught.

The rule covers:

- every `order.preview` that is not a stage review;
- the owner queue's hand-authored orders;
- every `strategies` order, judged on each leg's underlying;
- every manual `reduce`, single or portfolio, where only the leg on that
  underlying is refused.

The refusal names the waiting line. It says to transmit or delete it in
TWS, or to run `canary staging clear`. An unreadable record refuses.

The rule does not judge:

- the daemon's own orders: protection, the stop guard's shrinks, mandate
  cuts and the mandate reduction, proposals, exit plans, the index-hedge
  reduce, and the stock Add path, which stock-entry admission judges;
- a cancel;
- a modification that does not raise the order's quantity. The line it
  changes was working before, and refusing it could trap the person in an
  order they want to shrink.

Without this rule, a placed sale that closes a holding would be admitted as
a close beside a staged sale of it. Together they would open the short the
policy forbids.

- **Cover of a pending sold call.** A hand-placed sale of shares, or of a
  long call, counts every sold call on the underlying that works at the
  broker or waits staged on a contract not held long as a short call needing
  cover (`withPendingSoldCalls`). The sale is refused when it would leave
  such a call uncovered. Sold puts are left out. An unreadable record
  refuses a sale the rule judges.
- **Cover of a sell-to-open call itself.** The cover rule does not judge
  what an order opens, and a single sold call is admitted on
  `allow_option_sell_to_open` alone (`risk-policy.md`, "A hand-placed order
  never uncovers a short option"). Only the owner may
  change this. On the sold side, a policy that allows sell-to-open lets
  each waiting short option be judged alone: one per underlying, and at most
  the waiting cap.

## Caps

The two caps are `max_staged_waiting` and `max_staged_per_day`, in
`risk-policy.toml` `[order_limits]`. They are read from the file only
([risk-policy.md](risk-policy.md)).

| Key | What it counts | Written at start if missing | Allowed range |
| --- | --- | --- | --- |
| `max_staged_waiting` | This account's orders staged in the last 24 hours that are still `waiting` | 5 | 1 to 100 |
| `max_staged_per_day` | This account's orders staged in the last 24 hours | 20 | 1 to 1000 |

The daemon writes the missing keys at start, with the decision time, through
the existing policy migration. A missing key refuses staging and nothing
else.

TWS reports nothing about an untransmitted order: no API read lists it,
before or after a reconnect. So an order the person deleted in TWS counts as
waiting until one of these happens:

- 24 hours pass since it was staged;
- the broker reports its end;
- the person runs `canary staging clear` (`staging.clear`).

`staging.clear` accepts a human terminal origin only, because an assistant
that could clear the count could stage past the cap. Cleared orders still
count toward the 24-hour cap. A line older than 24 hours may still sit in
TWS (unproven), so more than the cap can face one Transmit All.

## The switch and the account tie

The switch:

- The switch lives in the staging state document, not in a platform
  setting. It is on by default.
- `staging.set` accepts any origin: `canary staging on|off`, or the MCP
  tool `canary_staging` with `action`.
- Off stops further staging. It removes nothing from TWS.
- A switch-off by a person at a terminal holds against an assistant. Only
  `canary staging on`, run in a terminal, undoes it.
- While the record is unreadable, the status reads off.

The account tie:

- Where `config.toml` enables trading, its mode and pins stand.
- Where it does not, the first staged order ties staging to the account the
  connected session reports. It also records the origin that staged. Both
  are written in the stored step that takes the order's slot.
- A refused request ties nothing. If the order is not sent, the tie it
  wrote is undone with it.
- A review never sets the tie: it reads the connected account.
- Where `config.toml` does not enable trading, the mode follows the account
  kind (a `DU` account is paper), and the client ID in use is the pinned
  one. Only the staging gate
  reads these three values (the account staging uses, the mode its kind
  implies and the pinned client ID). Every other gate still sees trading
  disabled.
- While TWS is logged in to another account than the tie, review and
  staging refuse.
- The tie moves only when a person at a terminal runs `canary staging on`.
  The MCP switch turns staging on and off and never touches the tie.

## The record

Staged orders live in the state document `order_staging` (version 1), not
in the order journal. The journal's reconcile sweep closes a row the broker
does not list after ten minutes, and an open send-attempted row counts as an
uncertain order elsewhere. An untransmitted order is never listed, so it
would trip both.

- **Broker errors.** The order ID is written into the record through the
  wire guard, before the frame. The connector keeps the IDs it staged. When
  the broker sends an error for one of them, the connector delivers it
  marked `Staged`. A refusal (codes
  103, 110, 200, 201, 202, 321) ends a waiting record and is not journalled.
  Any other code leaves the record waiting, so a warning never frees a
  place under the caps. After a restart or a connector rebuild that set of
  IDs is empty. A late refusal of an older line is then not heard, and its
  record waits out its 24 hours, holding its place under the caps.
- **An unreadable record.** If the daemon cannot read the record at start (a
  newer version, a corrupt document), it refuses staging. Every reader of
  what waits fails closed:
  - while a `[mandate]` is active, every option buy, placed or staged, is
    refused, because its premium cannot be measured;
  - under stock-entry admission, every stock Add is held, because its
    pending purchases are unknown;
  - no put reads as protection of held shares, so the gates judge it as an
    addition.

  Nothing else changes.
- **Record before frame.** The record is written before the frame. A
  definite non-send removes it. An uncertain send keeps it, and the caller
  is told to look in TWS before staging again.
- **States.** A record goes from `waiting` to `transmitted`, then to
  `filled` or `ended`. Ended means refused at transmit, cancelled, inactive,
  or cleared by the person.
  - States move on the order callbacks. TWS pushes these unasked after a
    Transmit and after a cancel in TWS, and they are matched before the
    journal pairs them.
  - When a record could have moved, `staging.status` makes one open-order
    read of at most 3 seconds.
  - A callback is matched by order ID, client ID, account and order
    reference. A status or error without a reference is matched only where
    the ID already names a record that has not ended. None is matched after
    three days, because order IDs repeat after a TWS reset.
  - On a configuration that enables no trading, the journal binds those
    reports to the staging gate's account and mode, the scope the review's
    row was written under.
  - An order transmitted and filled while the daemon was down stays
    `waiting` until it ages out.
- **Size and version.** The document keeps the last 1200 orders
  (`orderStagingKeep`). A build that finds a newer version refuses to load
  it, so an unknown switch is never read as on.
- **Fields.** Every record carries the contract ID (`con_id`) and the
  broker's commission bound from the review's WhatIf (`fee_upper`). The
  bound is in the order's currency, and absent when the broker gave none.
  A sale of an option also records the position held before it
  (`position_before`), and a buy-back the reference of its sale
  (`buy_back_of`). A sale staged by a build without `position_before` cannot
  be bought back this way.
  An option's record also carries `sec_type`, `expiry`, `strike`, `right`,
  `trading_class`, `local_symbol` and `multiplier`, all absent for a stock.
  A roll's record carries `sec_type` `BAG`, `multiplier`, the net price paid
  as `limit_price`, and `roll` with both legs; it has no `con_id` of its own.
  These fields are additive under version 1: the loader is `json.Unmarshal`
  with no unknown-field check, in this build and in v3.54.1.
- **Rollback.** v3.54.1 starts and reads the document, but its first write
  of the record rewrites it through its own types and drops these fields. A
  waiting option then reads as a stock order on its underlying. It still
  holds its place under the caps and the per-underlying refusal. But its
  premium is no longer counted, after rolling forward again too, until it
  leaves the window. A waiting stock buy that lost its `con_id` or
  `fee_upper` holds every stock-entry Add until it leaves the window (fail
  closed). So does one staged before these fields existed.
  A build without rolls that reads a waiting roll keeps its place under the
  caps and the per-underlying refusal, but does not count its premium until
  it leaves the window. Once transmitted, that build sees a combination whose
  legs it does not know and refuses other option purchases while it works.
- **The journal.** The review leaves its `previewed` journal event, as every
  review does. While the order waits, that row is not open and nothing
  counts it. Once a person transmits, the broker's first openOrder names the
  order by its reference. No open journal row pairs with it, because the
  review's row never was a broker order. So the lifecycle handler journals
  it on the staging record's match (reference, order ID, client, account).
  From then on the journal follows the order like a placed one. A roll's
  `previewed` event carries both legs, which is how every reader of a working
  order knows them: the exits hold back a contract the roll sells, and the
  premium limits count the net price once, beside other option purchases. The
  open-order report as Canary reads it carries no fills, so a partly filled roll or
  option purchase stays counted whole until it is done. While a roll works,
  the cash committed in its currency is unknown to the cash plan, which holds
  what depends on it.
- **Untried.** Two behaviours are untried, and nothing depends on them:
  cancelling an untransmitted order through the API, and whether a staged
  line survives a TWS restart (its record would wait out its 24 hours).

## Surfaces

- **CLI.** The commands are `canary staging [status]`,
  `canary staging on|off|clear`,
  `canary staging order buy|sell SYMBOL QTY --limit PRICE [--expiry YYYY-MM-DD --strike K --right C|P [--class CLASS] [--replaces ORDER_REF]] [--review]`,
  and
  `canary staging roll SYMBOL QTY --from-expiry YYYY-MM-DD --from-strike K --to-expiry YYYY-MM-DD --to-strike K --right C|P --limit NET_PRICE [--class CLASS] [--review]`.
  A staged option sale shows its reference, in the answer and in the status.
  A staged or reviewed option shows the contract and the total premium. The
  status names each staged option's contract. A roll shows both contracts with
  the position now and after, the net price paid, and whether the drawdown
  brake's exemption was used. On, off, clear, order and roll are
  confirm-class in the catalogue: an agent asks the user before running
  them. The daemon refuses `clear` and a moved tie from any origin but a
  human terminal.
- **MCP.** `canary_staging_order` reviews, then stages; with `review_only`
  it returns the review alone. The token is never returned to the
  assistant, and the origin is `agent`. An option is given as `symbol` (the
  underlying), `expiry` (YYYY-MM-DD or YYYYMMDD), `strike`, `right` (C, P,
  call, put), and optional `trading_class` and `multiplier`. These are the
  fields `canary_chains_live` returns. `replaces` names the staged sale a buy
  buys back; `review.buy_back` in the answer confirms it with the sale's
  reference, what it filled and what could still be bought back.
  `roll_from_expiry` and `roll_from_strike` name the held option of a roll;
  the other option fields then name the later one, and `review.roll` states
  both, the net price and `drawdown_brake_exemption_used`. Expiry, strike and right come all
  three or none, checked before any daemon call. The answer echoes the
  resolved contract, `position_effect` (opens, closes) and the total
  premium. `canary_staging` takes status, on and off. With
  `canary_reporting_setup`, these are the three MCP tools that do not only
  read.
- **App.** The app has no staging screen (`internal/app/web` carries no
  staging call).
- **Public pages.** They do not call the assistant side read-only, and do
  not describe order drafting as something only IBKR's connector does.

## Rollback and gates

- The release before staging (v3.53.3) reads `risk-policy.toml` strictly
  and refuses the two cap keys. The migration that writes them keeps its
  backup beside the file (`risk-policy.toml.bak-<release>-<time>`), and a
  rollback restores it. That release starts and serves on a store that
  holds the `order_staging` document.
- The full simulator tier is a development tool, not a landing gate. The
  simulated daemon always runs with a `[trading]` table, so no scenario
  covers the default configuration. The account tie at first use is proven
  by unit tests up to the sender seam.
- proof pending: first live staged order, first live staged option, first
  live buy-back of a staged sale, first live roll (its open and close marking
  included), and the account tie at first use on real
  TWS.

## Open

- Premium at risk after a buy-back uses the new price paid (above). Keeping
  the sold lot's price would need a stored price per contract that every
  reader of the measure consults, because the price paid is the broker's
  average cost and Canary stores none.
- The exit inventories do not read the staging record (see "Contract"
  above).
- A roll of an option other than a US dollar one with 100 shares a contract
  is refused.
- P3, seen on paper TWS: a large option chain's first read can time out
  (`chainPrewarmTimeout`), and the answer gives no hint to read again.
- P3: a line the person discarded in TWS ends as "refused by the broker
  (code 202)". The wording should say the person discarded it.
- P3: the terminal's open-orders row names an option order by its
  underlying alone.
