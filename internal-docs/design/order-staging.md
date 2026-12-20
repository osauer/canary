# Order staging

Canary writes one reviewed order to TWS with the transmit flag off. It waits
there as an untransmitted line until a person presses Transmit or deletes it.
For anyone touching `order.stage`, `staging.status`, `staging.set`, the
stage-only sender or the two MCP staging tools. Owner instructions
2026-12-15: 08:24 CET (stage in TWS, a person transmits there), 09:39 CET (in
the standard build, switched on, with an on/off switch in the CLI and MCP),
09:43 CET (caps of 5 waiting and 20 a day, in the policy file), 11:48 CET
(the account tie is set once, at first use), 20:51 CET ("Single-leg now",
asked whether the assistant may stage option orders: one option contract per
order, limit, day, buy or sell, every existing gate unchanged, sell-to-open
only where the policy allows it; spreads and rolls planned, not built). The
domain review of the same day added: only a person at a terminal moves the
tie, a review ties nothing, one order per instrument waits, and
`staging.clear`.

Code: `pkg/ibkr/stage_order.go`, `internal/daemon/order_staging.go`,
`internal/daemon/order_staging_store.go`, `internal/cli/staging.go`,
`internal/mcp/staging.go`; the premium count in
`internal/daemon/mandate_options_gate.go` (`addStagedOptionPremium`).

## Contract

- **Nothing transmits.** `StageOrderForSessionGuarded` builds its frame with
  an encoder that never sets `transmit` or `whatIf` (Order.proto fields 66
  and 65), and `requireHeldPlaceOrderFrame` refuses a frame that carries
  either before it is written. It always takes a fresh order ID.
- **Two shapes.** A stock or ETF (`STK`), or one option contract (`OPT`,
  since 2026-12-15 20:51 CET), bought or sold, `LMT` with an explicit price,
  `DAY`, regular hours, standing alone. Refused: combinations (`BAG`) and
  rolls, trail, attached stop, entry link, strategy group, bond, FX,
  futures, adaptive priority, OCA group, a price Canary picks (bounded or
  allowance limit) and orders outside regular hours. The request rule
  refuses another `sec_type`, and an option without expiry, strike and
  right, before any broker work; the reviewed draft the token signs must
  name one exactly resolved option (contract ID, `YYYYMMDD` expiry, strike,
  right, multiplier); the sender checks the same on the contract it is
  handed and still refuses any combo leg and a limit that is not positive.
- **Tick size.** An explicit limit is rounded to four decimals
  (`previewLimitPrice`) and never checked against the contract's price
  increment, for a staged option as for a placed one. The broker's WhatIf
  refuses an off-increment limit at review (code 110), so nothing is staged;
  Canary needs no rule of its own. The reviewed draft carries the
  contract's `min_tick`; no check reads it.
- **What bounds a staged option.** Written before the rule was loosened:
  `[order_limits].max_option_contracts` per order and the notional cap at
  contracts x limit x multiplier; with a `[mandate]`, the premium limits
  per name and for the book, which count the premium of every staged option
  buy still waiting (below); `allow_option_sell_to_open` (default false)
  decides a sale that opens a short, as for a placed order; the cover rule
  on a sold call; the broker's WhatIf; the two staging caps; one waiting
  order per underlying; and the person's Transmit. Worst case under the
  default policy: up to five waiting option buys, each at most the
  contract cap and the notional cap, whose premium (the most a bought
  option loses) the premium budget bounds together; under stock-entry
  admission, up to five waiting stock buys whose cost, shares and
  commission bounds the next Add counts together; a person transmitting
  a line after its 24 hours, or after `staging clear`, transmits premium
  the count no longer holds (below). Without a `[mandate]` there are no
  premium limits, for a placed option buy as for a staged one.
- **Its own token scope.** A review asked with `stage` mints a token of
  scope `stage`. No placing path accepts it and a placing token cannot
  stage. One review stages once; a replay is refused.
- **The preview's checks.** The review is `order.preview`: account and
  client pins, `[order_limits]`, the mandate, the broker's WhatIf. Staging
  then passes the same authorisation, risk binding and wire guard as a
  placed order, without the blocker that asks for a placing build. The freeze
  refuses it. A buy whose Add review carries warnings is refused, because a
  staged order has nobody to acknowledge them. Under stock-entry admission
  (`position_add.admission_contract`) the bind admits a staged stock buy's Add under the `stage` scope as it
  does under the placing scopes.
- **Undeclared capital warns.** Owner instruction 2026-12-15 17:00 CET
  ("Warn, don't refuse"): a staged risk-adding order on a policy that
  declares no risk capital carries the warning `capital_not_declared`
  instead of the drawdown brake's refusal, at the review, at admission and
  at the final send check (`riskPolicyBrakeFor`). A placed order is refused
  as before; with capital declared, a latch, a breach and stale or missing
  evidence refuse a staged order too; a latch refuses whatever the policy
  declares. What still bounds a staged buy without declared capital: the
  order limits, the two staging caps, one waiting order per instrument, the
  broker's WhatIf and the person's Transmit.
- **TWS only.** IB Gateway has no order window to transmit from; staging
  through it and through OpenD is refused (Gateway is recognised by its
  ports 4001 and 4002 only). TWS must have `Read-Only API` off, or it
  accepts no order frame; while the session's settings read reports it on,
  review and staging refuse and name the setting.
- **One order per underlying waits.** A waiting order is in neither the
  broker's reports nor an open journal row, so position effect, the cover
  rule and the WhatIf judge each order alone. A second order on a symbol
  (the stock, or an option's underlying) and currency is refused at review
  and at staging while one waits: another option on the name and the stock
  alike, because open-or-close is read from the position and a call sold
  against shares a waiting sale will sell reads as covered. The refusal
  names what waits ("AAA 2030-01-18 100 C (BUY 1)"). The key is this
  account's: an order staged on another account (the daemon switched
  between a paper and a live session on one state) blocks nothing here
  (owner instruction 2026-12-16 07:52 CET; `waitingFor` filters by the
  broker scope's account as `waitingStagedOrders` does). Symbol and
  currency stay the key: two listings in different currencies are
  different contracts, and the cover rule counts a pending sold call by its
  symbol whatever the currency. The two caps still count every recorded
  order, whatever its account: conservative, never fewer than wait. Orders
  a person or an assistant places are judged against the key too (below,
  "Position effect").
- **What a waiting staged order counts against.** One helper,
  `waitingStagedOrders` (`order_staging_store.go`), yields the staged orders
  that wait in TWS and no other reader sees: `waiting` inside the 24-hour
  window, for the book's account, never the order being judged, never one
  the broker's open orders or an open journal row already lists by its
  reference. Three readers use it, at review and again at admission under
  the broker-write lock: the premium limits (below); stock-entry admission
  (`stockAddEvidence`), where a waiting buy commits its cost and commission
  bound as cash and margin headroom and its shares count in the book and
  in `max_stock_pct_nlv`, and a waiting sale or option holds the Add as a
  working one does (`stagedCommitments`, `stagedOrderEvents`); and the
  protective-put cover (`pendingPutCover`), where a waiting put buy uses
  cover and a waiting share sale removes it. Stock-entry admission and the
  cash sweep's own plan share `commitmentsWithStaged` (owner instruction
  2026-12-16 07:52 CET for the sweep): waiting buys commit cost and
  commission bound per currency, transmitted ones are valued once from the
  record's bound, and an unreadable record leaves commitments unknown, so
  the sweep holds with its reason. The cover rule counts pending sold calls
  (below). The exit inventories do not read the record. The volatility gate
  (`mandateOrderBook`) counts no working order either, so a waiting order
  is no worse there.
- **Waiting option buys are committed premium.** `mandatePendingPremium`
  counts broker working orders and open journal rows, and every staged
  record that reads `waiting` inside the 24-hour window, for the book's
  account: quantity x multiplier x limit in base currency (the gate's own
  rates; no rate refuses), for a placed and a staged review alike, and at
  the final send check. The order being judged never counts itself (it is
  in the record before its frame), and an order the broker or the journal
  already lists by its reference is counted there, once. An unreadable
  record leaves the waiting premium unknown, so an option buy is refused
  while it lasts (decided 2026-12-15 21:13 CET: the premium gate fails
  closed); nothing else changes.
- **A transmitted staged buy.** Once a person transmits a staged buy,
  stock-entry admission counts the working buy from its staging record's
  commission bound (`fee_upper`): its remainder at its limit plus the whole
  bound, once, matched as the lifecycle follows it (order ID, client,
  account, reference). A transmitted record without a bound (an earlier
  build, a rollback) holds the Add until the buy fills or ends, as a
  working buy of unknown fee does (`transmittedStagedBuys`).
- **No later order takes a staged ID.** Whether TWS counts an untransmitted
  order in `nextValidId` is unproven, so the daemon raises the connector's
  order-ID floor above every recorded staged order, whatever its age, when
  it builds a connector. With an unreadable record the floor is unknown and
  staging is refused.
- **A staged ID is not a placed ID.** The sender does not record the order
  ID in `placedOrderIDs`: the change paths trust placed IDs without the
  broker's report, and a second `placeOrder` on a staged ID is what would
  transmit the held line.
- **Every build serves it.** `order.stage` is not behind the `trading` build
  tag. In a standard build it is the only write to the broker.

## Position effect

Decided on the owner's instruction of 2026-12-16 06:51 CET. An order a
person or an assistant starts by a command is refused on an underlying while
a staged order waits on it (`handPlacedStagedRefusal`, in `previewOrder` and
again in `bindPreviewOrderRiskAuthority`, so an order staged between review
and send is caught; code `staged_order_waiting`). That covers every
`order.preview` that is not a stage review, the owner queue's hand-authored
orders, and since 2026-12-16 07:52 CET every `strategies` order, judged on
each leg's underlying, and every manual `reduce`, single or portfolio, where
only the leg on that underlying is refused. The refusal names the waiting
line and says to transmit or delete it in TWS, or run `canary staging
clear`. An unreadable record refuses.

Not judged: the daemon's own orders (protection, the stop guard's shrinks,
mandate cuts and the mandate reduction, proposals, exit plans, the
index-hedge reduce, the stock Add path, which stock-entry admission judges),
a cancel, and a modification that does not raise the order's quantity (the
line it changes was working before; refusing it could trap the person in an
order they want to shrink). Without this rule a placed sale that closes a
holding would be admitted as a close beside a staged sale of it, together
opening the short the policy forbids.

- **Cover of a pending sold call.** A hand-placed sale of shares, or of a
  long call, counts every sold call on the underlying that works at the
  broker or waits staged on a contract not held long as a short call needing
  cover (`withPendingSoldCalls`), and is refused when it would leave it
  uncovered; sold puts are left out. An unreadable record refuses a sale the
  rule judges.
- **Cover of a sell-to-open call itself**, kept as documented: the cover
  rule does not judge what an order opens, and a single sold call is
  admitted on `allow_option_sell_to_open` alone (`risk-policy.md`, "A
  hand-placed order never uncovers a short option"). Changing that is the
  owner's call. On the sold side, a policy that allows sell-to-open lets
  each waiting short option be judged alone (one per underlying, at most the
  waiting cap).

## Caps

`risk-policy.toml` `[order_limits]` holds `max_staged_waiting` and
`max_staged_per_day`, read from the file only
([risk-policy.md](risk-policy.md)). Both count orders staged in the last 24
hours; the first counts those still `waiting`. The daemon writes 5 and 20 at
start where the keys are missing, with the decision time, through the
existing policy migration. A missing key refuses staging and nothing else.
Allowed ranges are 1 to 100 and 1 to 1000.

TWS reports nothing about an untransmitted order (no API read lists it,
before or after a reconnect), so one the person deleted in TWS counts as
waiting until 24 hours after it was staged, or until the broker reports its
end, or until the person runs `canary staging clear` (`staging.clear`, human
terminal origin only: an assistant that could clear the count could stage
past the cap). Cleared orders still count toward the 24-hour cap. A line
older than 24 hours may still sit in TWS (unproven), so more than the cap
can face one Transmit All.

## The switch and the account tie

- The switch is in the staging state document, not a platform setting. It is
  on by default and `staging.set` accepts any origin: `canary staging
  on|off`, or MCP `canary_staging` with `action`. Off stops further staging
  and removes nothing from TWS. A switch-off by a person at a terminal holds
  against an assistant: only `canary staging on`, run in a terminal, undoes
  it. While the record is unreadable the status reads off.
- Where `config.toml` enables trading, its mode and pins stand. Where it
  does not, the first staged order ties staging to the account the connected
  session reports and records the origin that staged, in the stored step
  that takes the order's slot; a refused request ties nothing, and an order
  that was not sent takes the tie it wrote with it. A review ties nothing:
  it reads the connected account. The mode follows the account kind (a `DU`
  account is paper) and the client ID in use is the pinned one. This overlay
  is read on the staging gate only; every other gate still sees trading
  disabled.
- While TWS is logged in to another account than the tie, review and staging
  refuse. The tie moves only when a person at a terminal runs `canary
  staging on`. The MCP switch turns staging on and off and never touches the
  tie.

## The record

Staged orders live in the state document `order_staging` (version 1), not
the order journal. The journal's reconcile sweep closes a row the broker
does not list after ten minutes, and an open send-attempted row counts as an
uncertain order elsewhere; an untransmitted order is never listed, so it
would trip both.

- The order ID is written into the record through the wire guard, before
  the frame. The connector keeps the IDs it staged and delivers a broker
  error for one, marked `Staged`; a refusal (codes 103, 110, 200, 201, 202,
  321) ends a waiting record and is not journalled, and any other code
  leaves the record waiting, so a warning never frees a place under the
  caps. After a restart or a connector rebuild that set is empty, so a late
  refusal of an older line is not heard and the record waits out its 24
  hours, holding its place under the caps.
- A record the daemon cannot read at start (a newer version, a corrupt
  document) refuses staging, and fails closed in every reader of what
  waits: while a `[mandate]` is active every option buy, placed or staged,
  is refused (its premium cannot be measured); under stock-entry admission
  every stock Add is held (its pending purchases are unknown); and no put
  reads as protection of held shares, so the gates judge it as an addition
  (decided 2026-12-15 21:13 CET for the premium, 21:43 CET for the others,
  at the coordinator's instruction). Nothing else.
- The record is written before the frame. A definite non-send removes it; an
  uncertain send keeps it and the caller is told to look in TWS before
  staging again.
- States: `waiting`, then `transmitted`, then `filled` or `ended`
  (refused at transmit, cancelled, inactive, or cleared by the person). They
  move on the order callbacks, which TWS pushes unasked after a Transmit and
  after a cancel in TWS, matched before the journal pairs them, and
  `staging.status` makes one open-order read of at most 3 seconds when a
  record could have moved. A callback is matched by order ID, client ID,
  account and order reference; a status or error without a reference only
  where the ID already names a record that has not ended; none after three
  days, because order IDs repeat after a TWS reset. On a configuration that
  enables no trading the journal binds those reports to the staging gate's
  account and mode, the scope the review's row was written under. An order
  transmitted and filled while the daemon was down stays `waiting` until it
  ages out.
- The document keeps the last 1200 orders (`orderStagingKeep`). A build
  that finds a newer version refuses to load it, so an unknown switch is
  never read as on.
- Every record carries the contract ID (`con_id`) and the broker's
  commission bound from the review's WhatIf (`fee_upper`, in the order's
  currency, absent when the broker gave none). An option's record also
  carries `sec_type`, `expiry`, `strike`, `right`, `trading_class`,
  `local_symbol` and `multiplier`, all absent for a stock. They are
  additive under version 1: the loader is `json.Unmarshal` with no
  unknown-field check, in this build and in v3.54.1. Rollback: v3.54.1
  starts and reads the document, but its first write of the record rewrites
  it through its own types and drops these fields. A waiting option then
  reads as a stock order on its underlying: it still holds its place under
  the caps and the per-underlying refusal, but its premium is no longer
  counted, after rolling forward again too, until it leaves the window. A
  waiting stock buy that lost its `con_id` or `fee_upper` holds every
  stock-entry Add until it leaves the window (fail closed), as does one
  staged before these fields existed.
- The review leaves its `previewed` journal event, as every review does.
  While the order waits that row is not open and nothing counts it. Once a
  person transmits, the broker's first openOrder names the order by its
  reference. No open journal row pairs with it (the review's row never was
  a broker order), so the lifecycle handler journals it on the staging
  record's match (reference, order ID, client, account); from then on the
  journal follows the order like a placed one.
- Untried, and nothing depends on them: cancelling an untransmitted order
  through the API, and whether a staged line survives a TWS restart (its
  record would wait out its 24 hours).

## Surfaces

- CLI: `canary staging [status]`, `canary staging on|off|clear`, `canary
  staging order buy|sell SYMBOL QTY --limit PRICE [--expiry YYYY-MM-DD
  --strike K --right C|P [--class CLASS]] [--review]`. A staged or reviewed
  option shows the contract and the total premium; the status names each
  staged option's contract. On, off, clear and order are confirm-class in
  the catalogue: an agent asks the user before running them, and the daemon
  refuses `clear` and a moved tie from any origin but a human terminal.
- MCP: `canary_staging_order` (review, then stage; `review_only` returns the
  review alone; the token is never returned to the assistant; origin
  `agent`). An option is `symbol` (the underlying), `expiry` (YYYY-MM-DD or
  YYYYMMDD), `strike`, `right` (C, P, call, put) and optional
  `trading_class` and `multiplier`, the fields `canary_chains_live` returns;
  all three of expiry, strike and right or none, checked before any daemon
  call. The answer echoes the resolved contract, `position_effect` (opens,
  closes) and the total premium and `canary_staging` (status, on, off). With
  `canary_reporting_setup` these are the three MCP tools that do not only
  read.
- The app has no staging screen (`internal/app/web` carries no staging call).
- Owner, 2026-12-15 18:01 CET ("Ack, the new wording is fine"): the public
  pages no longer call the assistant side read-only, and no longer describe
  order drafting as something only IBKR's connector does.

## Rollback and gates

- The release before staging (v3.53.3) reads `risk-policy.toml` strictly
  and refuses the two cap keys. The migration that writes them keeps its
  backup beside the file (`risk-policy.toml.bak-<release>-<time>`); a
  rollback restores it. That release starts and serves on a store that
  holds the `order_staging` document.
- Owner, 2026-12-15 18:11 CET: the full simulator tier is a development
  tool, not a landing gate. The simulated daemon always runs with a
  `[trading]` table, so no scenario covers the default configuration; the
  account tie at first use is proven by unit tests to the sender seam.
- proof pending: first live staged order, first live staged option, and the
  account tie at first use on real TWS.

## Open

- The exit inventories do not read the staging record (see "Contract"
  above).
- P3, seen on paper TWS 2026-12-16: a large option chain's first read can
  time out (`chainPrewarmTimeout`) and the answer gives no hint to read
  again.
- P3: a line the person discarded in TWS ends as "refused by the broker
  (code 202)"; the wording should say the person discarded it.
- P3: the terminal's open-orders row names an option order by its
  underlying alone.
