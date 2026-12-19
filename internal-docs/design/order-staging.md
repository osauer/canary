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
  staged order has nobody to acknowledge them.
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
  symbol whatever the currency (`TestCoverRuleSeesAStagedCallInAnotherCurrency`).
  The two caps still count every recorded order, whatever its account:
  conservative, never fewer than wait. Orders a person or an assistant
  places are judged against the key too (below, "Position effect").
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
  (below). The exit inventories do not read the record; see "Open" below. Shown by
  `TestSimulatedTWSStagedStockBuyCountsInStockEntryAdmission` (before the
  count: 175 SYNA beside 60 waiting SYNB, as if nothing waited; after: 32,
  7,171 USD committed) and `TestProtectivePutCountsWaitingStagedOrders`,
  both failing on the code before 2026-12-15 21:43 CET.
- **Waiting option buys are committed premium.** `mandatePendingPremium`
  counts broker working orders and open journal rows; a waiting staged
  option buy is in neither, so until 2026-12-15 (found in review, shown by
  `TestMandatePremiumCountsWaitingStagedOptionBuys` failing on the old
  code) several on different underlyings each passed the book's premium
  budget alone. Now every record that reads `waiting` inside the 24-hour
  window, for the book's account, counts quantity x multiplier x limit in
  base currency (the gate's own rates; no rate refuses), for a placed and a
  staged review alike, and at the final send check. The order being judged
  never counts itself (it is in the record before its frame), and an order
  the broker or the journal already lists by its reference is counted
  there, once. An unreadable record leaves the waiting premium unknown, so
  an option buy is refused while it lasts (decided 2026-12-15 21:13 CET:
  the premium gate fails closed); nothing else changes.
- **No later order takes a staged ID.** Whether TWS counts an untransmitted
  order in `nextValidId` is unproven, so the daemon raises the connector's
  order-ID floor above every staged order it still follows (three days) when
  it builds a connector.
- **A staged ID is not a placed ID.** The sender does not record the order
  ID in `placedOrderIDs`: the change paths trust placed IDs without the
  broker's report, and a second `placeOrder` on a staged ID is what would
  transmit the held line.
- **Every build serves it.** `order.stage` is not behind the `trading` build
  tag. In a standard build it is the only write to the broker.

## Caps

`risk-policy.toml` `[order_limits]` holds `max_staged_waiting` and
`max_staged_per_day`, read from the file only
([risk-policy.md](risk-policy.md)). Both count orders staged in the last 24
hours; the first counts those still `waiting`. The daemon writes 5 and 20 at
start where the keys are missing, with the decision time, through the
existing policy migration. A missing key refuses staging and nothing else.
Allowed ranges are 1 to 100 and 1 to 1000.

TWS reports nothing about an untransmitted order, so one the person deleted
in TWS counts as waiting until 24 hours after it was staged, or until the
person runs `canary staging clear` (`staging.clear`, human terminal origin
only: an assistant that could clear the count could stage past the cap).
Cleared orders still count toward the 24-hour cap. A line older than 24
hours may still sit in TWS (unproven), so more than the cap can face one
Transmit All.

## The switch and the account tie

- The switch is in the staging state document, not a platform setting. It is
  on by default and `staging.set` accepts any origin: `canary staging
  on|off`, or MCP `canary_staging` with `action`. Off stops further staging
  and removes nothing from TWS.
- Where `config.toml` enables trading, its mode and pins stand. Where it
  does not, the first staged order ties staging to the account the connected
  session reports and records the origin that staged, in the stored step
  that takes the order's slot; a refused request ties nothing. A review ties
  nothing:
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
  leaves the record waiting, so a warning never frees a place under the caps. After a restart that set is empty, so a late refusal of
  an older line is not heard and the record waits out its 24 hours.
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
  move on the order callbacks, matched before the journal pairs them, and
  `staging.status` makes one open-order read of at most 3 seconds when a
  record could have moved. A callback is matched by order ID, client ID,
  account and order reference; a status or error without a reference only
  where the ID already names a record that has not ended; none after three
  days, because order IDs repeat after a TWS reset. On a configuration that
  enables no trading the journal binds those reports to the staging gate's
  account and mode, the scope the review's row was written under (until
  2026-12-15 17:27 CET it bound them to the mode "disabled", every append
  failed and the journal was left uncertain; found on paper). An order transmitted and
  filled while the daemon was down stays `waiting` until it ages out.
- The document keeps the last 1200 orders (`orderStagingKeep`). A build
  that finds a newer version refuses to load it, so an unknown switch is
  never read as on.
- Every record carries the contract ID (`con_id`) and the broker's
  commission bound from the review's WhatIf (`fee_upper`, in the order's
  currency, absent when the broker gave none). An option's record also
  carries `sec_type`, `expiry`, `strike`, `right`, `trading_class`,
  `local_symbol` and `multiplier`, all absent for a stock. They are
  additive under version 1: the loader is
  `json.Unmarshal` with no unknown-field check, in this build and in
  v3.54.1 (`TestStagingRecordOptionFieldsAreAdditive` decodes such a
  document with v3.54.1's types). Rollback: v3.54.1 starts and reads the
  document, but its first write of the record rewrites it through its own
  types and drops these fields. A waiting option then reads as a stock order
  on its underlying: it still holds its place under the caps and the
  per-underlying refusal, but its premium is no longer counted, after
  rolling forward again too, until it leaves the window. A waiting stock
  buy that lost its `con_id` or `fee_upper` holds every stock-entry Add
  until it leaves the window (fail closed), as does one staged before these
  fields existed.
- The review leaves its `previewed` journal event, as every review does.
  While the order waits that row is not open and nothing counts it. Once a
  person transmits, the broker's first openOrder names the order by its
  reference. No open journal row pairs with it (the review's row never was
  a broker order), so the lifecycle handler journals it on the staging
  record's match (reference, order ID, client, account); from then on the
  journal follows the order like a placed one. The scenario asserts it open
  while it works, then filled, closed and never send-attempted. Until
  2026-12-15 14:45 CET the handler dropped that first report and the order
  appeared in `orders.open` only once it filled.

## Surfaces

- CLI: `canary staging [status]`, `canary staging on|off|clear`, `canary
  staging order buy|sell SYMBOL QTY --limit PRICE [--expiry YYYY-MM-DD
  --strike K --right C|P [--class CLASS]] [--review]`. A staged or reviewed
  option shows the contract and the total premium; the status names each
  staged option's contract. On, off,
  clear and order are confirm-class in the catalogue: an agent asks the user
  before running them, and the daemon refuses `clear` and a moved tie from
  any origin but a human terminal.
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

## Proof

- Single-leg options, 2026-12-15 21:13 CET. Unit tests:
  `TestStageAnOptionContract` (review, record, the exact contract handed to
  the sender), `TestOneStagedOrderPerUnderlyingWaits`,
  `TestStagedOptionKeepsTheOrderGates` (sell-to-open refused by default and
  admitted where allowed, a closing sale, the contract cap),
  `TestStageReviewRefusesOtherShapes` (the refused shapes, none reaching a
  quote read), `TestMandatePremiumCountsWaitingStagedOptionBuys` and
  `TestMandateBudgetGateHoldsWaitingStagedPremium` (both fail without the
  count), `TestJournalFollowsATransmittedOptionWithoutATradingTable`,
  `TestStagingRecordOptionFieldsAreAdditive`, and in `pkg/ibkr`
  `TestStageOrderWritesAHeldOptionFrame` (the frame read by IBKR's own
  `Contract.proto` numbers: conId 1, secType 3, lastTradeDateOrContractMonth
  4, strike 5, right 6, multiplier 7, tradingClass 12; no comboLegs 20; no
  `Order.proto` whatIf 65 or transmit 66) and `TestStageOrderRefusesOtherShapes`.
  Simulator: `TestSimulatedTWSStagedOptionWaitsForAPersonsTransmit` drives
  the daemon and wire client: a sell-to-open refused under the default
  policy; a one-contract call buy staged held, its frame carrying the
  option's identity as the broker's field table reads it and nothing the
  broker drops; nothing listed, working or filled while it waits; the record
  carrying the contract; another option and the stock on the underlying
  refused; the staging token refused on place; a second waiting call on
  another underlying staged and both premiums counted as committed, then
  the first counted once after its Transmit; the record and the journal
  following `TransmitHeld` to filled; the freeze refusing. No simulated
  daemon runs with a `[mandate]`, so the scenario reads the premium count
  directly rather than through a refused review. First live staged option:
  `proof pending: first live staged option`.
- Tick size: an explicit limit is rounded to four decimals
  (`previewLimitPrice`) and never checked against the contract's price
  increment, for a staged option as for a placed one. Paper TWS checks it
  at review: the WhatIf of a 0.053 limit on a call with a 0.01 increment
  came back rejected with code 110 ("The price does not conform to the
  minimum price variation for this contract") and nothing was staged
  (paper bullet below). The simulator refuses the same way, on WhatIf and
  on place. An off-increment option limit
  is therefore stopped by the broker's own check before a line is held; no
  rule of Canary's is needed.
- Paper, first staged option, 2026-12-16 07:02 to 07:04 CET: isolated
  standard-build daemon at fba1475d (no `[trading]` table), paper TWS on
  7497, client 71, driven through `canary mcp` over stdio, US options
  closed. `canary_chains_expiries` and `canary_chains_live` gave the SPY
  2027-01-15 strikes with contract ids from the prior close. `review_only`
  of BUY 1 SPY 2027-01-15 693 C at 0.05 returned the resolved contract,
  `position_effect` opens, a total premium of 5 USD and an accepted WhatIf,
  and staged nothing; the same at 0.053 was rejected by the WhatIf (tick
  bullet above). The order at 0.05 staged: one record, `waiting`, with the
  contract identity. A SPY stock order was then refused naming the waiting
  call; SELL 1 of an AAPL call the account does not hold was refused for
  `allow_option_sell_to_open`; BUY 1 AAPL at 230 staged as a second line.
  Staging off through `canary_staging` refused a review, on restored it,
  and both lines stayed listed. The paper WhatIf reported a commission of
  0 on the closed session, so neither record carries `fee_upper`. Seen on
  the way: the first chain read of each of two SPY expiries returned every
  leg `subscribe_error` without a contract id, and the repeat read was
  whole; MSFT read whole the first time. The bulk contract lookup for a
  large chain outran `chainPrewarmTimeout` on paper TWS (inferred from the
  timing, not traced). Open, P3: the first answer gives no hint to read
  again. The person's part, 07:20 CET: the owner pressed Transmit on the
  option line and the record read `transmitted (broker: Submitted)`, the
  order in `canary orders open` as Submitted with its contract identity in
  the JSON; the owner discarded the stock line in TWS and its record ended
  at once on the broker's code 202, freeing its place without `canary
  staging clear`. Two wordings seen, both open: the ended record reads
  "refused by the broker (code 202)" for a line the person discarded, and
  the terminal's open-orders row names an option order by its underlying
  alone ("BUY 1 SPY LMT 0.0500 DAY"; the renderer is unchanged since
  v3.54.1). Not exercised: the fill of a transmitted option and the cancel
  of the working order. The placed-beside-staged refusal of e9b3aa9a is
  not in this build: simulator-proven only.
- Standard build as a process, merged tree at a8f22a1a, 2026-12-15 22:07
  CET: `canary-sim` and `canary` built without the `trading` tag, driven
  through `canary mcp` over stdio. `canary_add_search` returned the
  synthetic listings; `canary_chains_expiries` five expiries with IV;
  `canary_chains_live` five strikes with bid, ask, IV, delta, gamma, theta,
  vega, open interest and the contract id on every call leg. The chain
  answer's `symbol`, `expiry`, `strike` and `trading_class` went back
  unchanged into `canary_staging_order`: `review_only` returned the
  resolved contract (con_id, local symbol, multiplier 100), `position_effect`
  opens and a total premium of 137 USD for one contract at 1.37, and staged
  nothing; the second call staged it, the record read `waiting` with the
  contract identity and `fee_upper`; a stock order on the same underlying
  was refused naming the waiting option; `canary-sim ctl transmit` took the
  record to `filled` and `canary orders history` to Filled. This is the
  hand-off between the chain tools and option staging, which each side's
  own tests cover only in halves. The reviewed draft carries the contract's
  `min_tick`, so the tick check named above has its input; none is built.
- Probed with throwaway tests at a8f22a1a, 2026-12-15 22:10 CET (each
  outcome was "admitted"); closed or kept on the owner's instruction of
  2026-12-16 06:51 CET:
  - Position effect, closed. An order a person or an assistant starts by a
    command (every `order.preview` that is not a stage review, the owner
    queue's hand-authored orders, and since 2026-12-16 07:52 CET every
    `strategies` order, judged on each leg's underlying, and every manual
    `reduce`, single or portfolio, where only the leg on that underlying is
    refused) on an underlying is refused while a staged order waits on it (`handPlacedStagedRefusal`: in `previewOrder` and again in
    `bindPreviewOrderRiskAuthority`, so an order staged between review and
    send is caught; code `staged_order_waiting`). The refusal names the
    waiting line and says to transmit or delete it in TWS, or run `canary
    staging clear`. An unreadable record refuses. Not judged: the daemon's
    own orders (protection, the stop guard's shrinks, mandate cuts and the
    mandate reduction, proposals, exit plans, the index-hedge reduce, the
    stock Add path, which stock-entry admission judges), a cancel, and a
    modification that does not raise the order's quantity (the line it
    changes was working before; refusing it could trap the person in an
    order they want to shrink). Before, a placed sale that closes a holding
    was admitted as a close beside a staged sale of it, together opening
    the short the policy forbids. Tests:
    `TestHandPlacedReviewRefusedWhileAStagedOrderWaits` (stock and option),
    `TestHandPlacedStagedRefusalScopes`, `TestReduceRefusedWhileAStagedOrderWaits`,
    a step in `TestSimulatedTWSStagedOrderWaitsForAPersonsTransmit` and
    `TestSimulatedTWSStagedLineHoldsStrategyAndReduce`.
  - Cover of a pending sold call, closed. A hand-placed sale of shares, or
    of a long call, now counts every sold call on the underlying that works
    at the broker or waits staged on a contract not held long as a short
    call needing cover (`withPendingSoldCalls`), and is refused when it
    would leave it uncovered; sold puts are left out. An unreadable record
    refuses a sale the rule judges. Test:
    `TestShareSaleKeepsCoverForPendingSoldCalls`.
  - Cover of a sell-to-open call itself, kept as documented: the cover rule
    does not judge what an order opens, and a single sold call is admitted
    on `allow_option_sell_to_open` alone (`risk-policy.md`, "A hand-placed
    order never uncovers a short option": "A sale that opens a short option
    stays with `AllowOptionSellToOpen`"). Changing that is the owner's call.
  - Cash sweep, closed 2026-12-16 07:52 CET: its plan counts waiting and
    transmitted staged buys through `commitmentsWithStaged`
    (`TestCashSweepCountsStagedBuys`).
  The volatility gate (`mandateOrderBook`) counts no working order either,
  so a waiting order is no worse there. On the sold side, a policy that allows sell-to-open
  lets each waiting short option be judged alone (one per underlying, at
  most the waiting cap). After a person transmits a staged buy, stock-entry
  admission counts the working buy from its staging record's commission
  bound (`fee_upper`): its remainder at its limit plus the whole bound,
  once, matched as the lifecycle follows it (order ID, client, account,
  reference). A transmitted record without a bound (an earlier build, a
  rollback) still holds the Add until the buy fills or ends, as a working
  buy of unknown fee does (`transmittedStagedBuys`; the scenario asserts
  the count, `TestTransmittedStagedBuyCountsFromItsRecord` the rest).
- A staged stock buy on a policy with stock-entry admission
  (`position_add.admission_contract`) was reviewed with its Add review and
  then refused at the stage step ("Add modification needs a new review"):
  the bind admitted the Add only under the placing scopes. Fixed 2026-12-15
  21:13 CET; `TestStagedStockBuyUnderStockEntryAdmission` failed before.

- Paper account, server version 203, 2026-12-15: an untransmitted order
  showed in TWS with a Transmit button, appeared in no API read before or
  after a reconnect, and after the person transmitted it was listed as
  Submitted under Canary's client ID.
- Simulator: `TestSimulatedTWSStagedOrderWaitsForAPersonsTransmit` in
  `internal/daemon/twssim_staging_trading_test.go` drives the daemon and
  wire client: a held frame without transmit, nothing listed or filled, no
  open order, the staging token refused on place, a second order in the
  instrument refused, the record and the journal following `TransmitHeld`
  to filled, the freeze refusing. The simulator's start guard demands a
  pinned account and live mode, so the configuration that enables no
  trading is proven by the unit tests to the sender seam, not by a
  scenario.
- Paper, isolated standard-build daemon with no `[trading]` table,
  2026-12-15 13:02 CET: the caps were written at first start; status, the
  switch and the refused clear from an agent origin behaved as specified; a
  buy review was refused by the drawdown brake ("Capital
  evidence is missing", then "stale" once the capital keys were declared
  without a reconciliation). No line was written to TWS in that run: the
  brake's reconciliation evidence needs broker statements or a person's
  sign-off. The daemon path to a held line on real TWS is therefore proven
  only in the simulator; the held frame itself was proven on paper by the
  earlier probe.
- Owner instruction 2026-12-15 17:00 CET ("Warn, don't refuse"): a staged
  risk-adding order on a policy that declares no risk capital carries the
  warning `capital_not_declared` instead of the brake's refusal, at the
  review, at admission and at the final send check
  (`riskPolicyBrakeFor`). Nothing else about the brake changed: a placed
  order is refused as before, and with capital declared a latch, a breach
  and stale or missing evidence refuse a staged order too; a latch refuses
  whatever the policy declares. What still bounds a staged buy without
  declared capital: the order limits, the two staging caps, one waiting
  order per instrument, the broker's WhatIf and the person's Transmit.
  Paper, same isolated daemon, 17:03 CET: the review of a one-share buy
  passed with that warning and the broker's WhatIf accepted; review only,
  no line written.
- Paper, same isolated daemon (no `[trading]` table, no declared capital),
  2026-12-15, on the owner's go for that one order: 17:18 CET the daemon
  staged a one-share buy far below the market; the record read `waiting`,
  `orders.open` was empty and the owner saw the untransmitted line in TWS.
  17:26 CET he pressed Transmit: the record read `transmitted (broker:
  Submitted)`. The journal did not follow (the defect above); with the fix,
  after a daemon restart, 17:28 CET: `orders.open` lists the order and the
  journal row reads Submitted, with no warning in the log. The daemon path
  to a held line and its follow after Transmit are thereby proven on real
  TWS, paper. 17:40 CET he cancelled the order in TWS: the record read
  `ended (broker: Cancelled)`, `orders.open` was empty and the journal row
  read Cancelled, with no warning in the log. First live order: proof
  pending.
- Owner, 2026-12-15 18:01 CET ("Ack, the new wording is fine"): the public
  pages no longer call the assistant side read-only. Left the pages:
  "Read-only by default", "Read-only MCP tools", "The read-only boundary",
  "Local and read-only", "No order tool for the assistant", "with no order
  tools" on the server card, the plugin keyword "read-only", and order
  drafting as something only IBKR's connector does. The changelog names
  this at release.
- Owner, 2026-12-15 18:11 CET: the full simulator tier is a development
  tool, not a landing gate; this branch landed on the staging scenario and
  the full tier's green run at 8f1d80b5. The simulated daemon always runs
  with a `[trading]` table, so the tier cannot see the default
  configuration; both defects of that afternoon were found on paper.
- Standard build as a process, 2026-12-15 13:16 CET: `canary-sim` built
  without the `trading` tag, the untagged `canary` CLI and `canary mcp`
  against it. The CLI and the MCP tool each staged an order through the real
  WhatIf and the real sender; `review_only` staged nothing and returned no
  token; `canary-sim ctl transmit ID` (the person's Transmit) took the record
  and `canary orders history` to filled; an unknown order tool was refused.
  That stack pins its account in the configuration, so the account tie at
  first use stays proven by unit tests and unproven on real TWS.
- Rollback: the release before this one reads `risk-policy.toml` strictly
  and refuses the two new keys. The migration that writes them keeps its
  backup beside the file (`risk-policy.toml.bak-<release>-<time>`); a
  rollback restores it. The previous release starts and serves on a store
  that holds the `order_staging` document (checked 2026-12-15 13:19 CET
  against v3.53.3). The release notes must say so.
- Decided 2026-12-15 17:00 CET: undeclared capital warns a staged buy
  instead of refusing it (above).
- Proven on paper 2026-12-15: TWS pushes the reports unasked after Transmit
  and after a cancel in TWS. Not tried, and no feature depends on it:
  cancelling an untransmitted order through the API, and whether a staged
  line survives a TWS restart (its record would wait out its 24 hours).
  Nothing has been staged on a live account: `proof pending: first live
  order`.

## Open at landing (2026-12-15 18:25 CET)

On local main since de39f6cd. Released as v3.54.0 on 2026-12-15 19:11 CET
and installed on the live daemon at the tag.

- First live order: proof pending. Installed on the live daemon on
  2026-12-15 18:26 CET (trading build, `store-compat: OK` against v3.53.3);
  the caps were written to the policy with a backup and staging read on.
  A review of a one-share buy was refused by the engaged drawdown brake, as
  specified for declared capital. The owner skipped a live staged line
  (18:27 CET), so no line has been written to a live TWS.
- Release notes must say: a rollback to v3.53.3 needs the risk-policy backup
  written at the first start restored, because that build rejects the two
  staging cap keys.
- Closed before the release, 2026-12-15 18:40 CET (owner: "no loose ends"):
  a person's switch-off at a terminal holds against an assistant, and only
  `canary staging on` in a terminal undoes it; the order-ID floor covers
  every recorded staged order, whatever its age; the status view reads off
  while the record is unreadable; an order that was not sent takes the
  account tie it wrote with it.
- By design, not defects: with an unreadable record the order-ID floor is
  unknown and staging is refused; a broker error that arrives after a
  connector rebuild is not heard, and that record waits out its 24 hours,
  holding its place under the caps.
- The simulated daemon cannot run without a `[trading]` table, so no
  scenario covers the default configuration.
