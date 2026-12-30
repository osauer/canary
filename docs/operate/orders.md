# Gated orders and the trading build

Updated: 2026-12-30 10:55 CET

After this page you know what Canary can send to IBKR, what it refuses, and
what each order needs from you before it leaves.

The standard `canary` binary contains no code that sends an order to the
market. It can preview an order once `[trading].mode` is `paper` or `live`,
and it refuses every place, modify, cancel, exercise and submit with
`trading_disabled` before anything is sent. The one thing it writes to the
broker is a [staged order](#staged-orders): a line in TWS that does nothing
until you press Transmit there. Sending an order needs the separate trading
binary, which the installer and updater never select on their own. Download
`canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` from the release, verify it as in
[Verifying a download](../reference/releases.md#verifying-a-download), and put
its `canary` in place of the installed one.

Four rules hold in every build:

- A preview never transmits. `canary order preview` asks IBKR to evaluate the
  order (a WhatIf) and returns a signed token for that exact draft. The token
  is valid for 10 minutes and for one use. It is not permission to send.
- An order goes out on your instruction for that exact transaction. The
  exceptions are ones you set up yourself: a bucket (a category of proposed
  order) you pre-authorised in a policy file, or a strategy you set live,
  while a standing authority you signed on a paired device stands; and a queued
  authorisation you signed
  ([Protection](protection.md#pre-authorised-buckets)). Three things need no
  instruction: Canary shrinks or cancels a stop it placed itself, it
  [puts such a stop back](protection.md#when-a-sale-fails-after-its-stop-was-changed)
  when the sale it made room for fails, and it cancels a buy when IBKR refused
  the stop attached to it and never confirmed the buy. An alert, plan, proposal, preview, earlier
  instruction or "ready" status is never authority for a new order.
- An agent with shell access can run the same order commands. Canary checks
  its orders against your limits but
  [cannot check that you asked for them](../start/agentic-trading.md#what-it-takes-to-send-an-order).
- The MCP server has no tool that previews for submission, places, modifies,
  cancels or exercises, and no configuration adds one. One tool stages an
  order in TWS for you to transmit, and one switches staging on or off.

## Staged orders

Every build can stage an order: Canary reviews it, then writes it to TWS as
an untransmitted line. Nothing reaches the market until you press Transmit on
that line in TWS. You can also delete it there. Staging is on from the start;
`canary staging off` and `canary staging on` switch it, and so does the
`canary_staging` MCP tool. When you switch it off in a terminal it stays
off: an assistant cannot switch it back on, only `canary staging on` in a
terminal does.

```sh
canary staging order buy SAP 10 --limit 180 --market de --review   # the review only
canary staging order buy SAP 10 --limit 180 --market de            # review, then stage
canary staging order buy AAPL 1 --limit 2.35 --expiry 2027-01-15 --strike 250 --right C --review   # one call option, the review only
canary staging order buy AAPL 1 --limit 2.35 --expiry 2027-01-15 --strike 250 --right C --replaces ORDER_REF   # buy back what a staged sale sold today
canary staging roll AAPL 1 --from-expiry 2027-01-15 --from-strike 250 --to-expiry 2027-06-18 --to-strike 260 --right C --limit 4.50 --review   # move a held call to a later expiry
canary staging                                                     # what is staged, and the caps
canary staging clear                                               # you deleted the waiting lines in TWS
```

An assistant does the same with `canary_staging_order`.

- **Three shapes.** A stock or ETF, a roll (below), or one option contract (a single call or
  put, named by the stock or index it is written on, its expiry, its strike
  and whether it is a call or a put: `--right C` or `--right P`), bought or
  sold at a limit price, for the day, in regular trading hours, standing alone. For an
  option the quantity is contracts and the limit is the premium per share;
  the review shows the contract IBKR found and the total premium (contracts
  x limit x the contract's multiplier, the number of shares one contract
  covers). Where an underlying lists more than one class of
  options (SPX and SPXW), give the class with `--class`. Spreads and
  other orders with several legs, bonds, futures, stops, brackets, changes
  and cancels are not staged: place those yourself in TWS.
- **Selling an option you do not hold is refused** unless your
  `risk-policy.toml` allows it (`allow_option_sell_to_open` under
  `[order_limits]`, off unless you turn it on). A
  sale of an option you hold, which closes it, is staged.
- **You can sell an option and buy the same contract back on the same day**,
  for example to realise a loss and stay invested. Stage the sale, transmit
  it in TWS and wait until it fills. Then stage the buy with
  `--replaces` and the sale's reference, which `canary staging` shows. Canary
  checks that the contract is the same, how many contracts the sale really
  filled, and that nothing else changed the position. The buy then passes the
  drawdown brake, the option contract cap and the order cap, because it only
  restores what you held. Those caps then do not catch a limit price typed
  too high: read the total premium in the review, and the limit in TWS before
  you transmit. Every other check applies. Each sold contract can be replaced
  once. If the order does not qualify, Canary refuses it and says why. It
  never stages it as an ordinary buy instead.
- **You can roll an option you hold into a later expiry** as one order: it
  sells the contract you hold and buys one that expires later on the same
  underlying, a call for a call or a put for a put, at the same strike or
  another. The limit is the net price you pay per share, the later option's
  price less the held one's, and it must be above zero. Canary counts that net
  price as the order's size. A roll that fits your order cap passes the
  drawdown brake, which would refuse an ordinary purchase; the option
  contract cap, the mandate's limits and every other check apply. Each roll is
  judged on its own. A roll at zero or for a credit you place yourself in TWS.
- **TWS only, with `Read-Only API` off.** IB Gateway has no order window to
  transmit from, so Canary refuses to stage through it. It never stages
  through OpenD. In TWS, untick Global Configuration → API → Settings →
  `Read-Only API`; while it is ticked TWS accepts no order from the API, and
  Canary refuses to stage and says so. Unticking it lets any program
  connected to the TWS API send orders, not only Canary.
- **The same review as a preview.** The order is checked against your account,
  `[order_limits]` and your rules, and IBKR evaluates it (a WhatIf) for margin
  and commission. A buy that adds to a stock you already hold gets a second
  review of the enlarged position; if that review has warnings of its own
  the buy is refused, and you place that one yourself in TWS.
- **A buy is checked against your risk capital, once you have declared it.**
  With `[capital]` and `[drawdown]` filled in in `risk-policy.toml`
  ([Risk policy](../understand/risk-policy.md)), Canary refuses to stage an
  order that adds risk while your loss limit is reached, or while it cannot
  check it: the figures are stale or not yet checked against your broker
  statements (`canary setup reporting`). The refusal names the input. Until
  you declare a risk capital, a staged buy is not checked against a loss
  limit and its review says so in a warning. A sale that reduces a holding
  is never held back by this.
- **Two caps.** `[order_limits]` in `risk-policy.toml` holds
  `max_staged_waiting` (Canary writes 5) and `max_staged_per_day` (Canary
  writes 20), each counted over 24 hours
  ([Order limits](../understand/policy.md#order-limits)).
- **One order per underlying.** While an order on a name waits in TWS,
  Canary stages no second one on that name: not another option on it and
  not the stock. A waiting order is in none of the broker's reports, so a
  second review could not count it: two sales of one holding would each
  pass alone, and a call sold against shares that a waiting sale is about to
  sell would look covered. The same holds for an order you place through
  Canary: while a staged order waits on a name, Canary refuses to review a
  new order on it. Transmit or delete the waiting line in TWS first, or run
  `canary staging clear` if you already deleted it.
- **Waiting option buys count against your premium limits.** With a
  `[mandate]` in `risk-policy.toml`
  ([Risk policy](../understand/risk-policy.md)), every option buy is checked against the
  premium you may have at risk on one name and across the book. The premium
  of each staged option buy that still waits in TWS is counted there, beside
  your working orders, so several waiting buys cannot pass the limit one at
  a time.
- **One account.** Staging uses the account in `config.toml` if one is set
  there. Otherwise the first staged order ties staging to the account TWS is
  logged in to. A different account is refused until you run
  `canary staging on` in a terminal yourself while logged in to it. An
  assistant cannot move the tie.
- **A day order, reviewed once.** If you transmit the line on a later day it
  works then, at the staged limit, without a new review. Canary cannot see
  or remove a waiting line, and stops counting it after 24 hours: delete in
  TWS the lines you do not want. TWS shows the order, not Canary's review
  or its warnings; those are in what `canary staging order` printed or the
  assistant showed you.
- **The freeze applies.** A frozen book stages nothing.

What Canary can and cannot see of a staged order:

| State | Meaning |
|---|---|
| `waiting` | Written to TWS and not yet transmitted. TWS reports nothing about an untransmitted order, so one you deleted there still reads `waiting`, and counts against the cap, until 24 hours after it was staged or until you run `canary staging clear` in a terminal. |
| `transmitted` | You pressed Transmit; the order is working at IBKR. |
| `filled` | The order filled. |
| `ended` | IBKR refused it when you transmitted it, it was cancelled or made inactive after that, or you cleared it. |

No Canary order view shows a staged order while it waits; `canary staging`
is where to look, and it follows the order to its fill once you transmit
it. `canary orders` shows a transmitted one too, as an open order while it
works. Cancel or change it in TWS.

If the connection drops while Canary is writing the order, it says the order
may have reached TWS. Look for the line there before staging it again.

## What the trading build can send

- A single stock, ETF or option order: `canary order preview`, then
  `canary order place --preview-token TOKEN` or
  `canary order modify ID --preview-token TOKEN`.
- A buy or sale of one government or investment-grade bill or bond
  ([Bond orders](#bond-orders)).
- A close or reduction that Canary proposed (`canary proposals submit`,
  `canary proposals reduce`), including selling Micro E-mini S&P 500 futures
  as an index hedge and buying a held hedge back. See
  [Protection and risk reduction](protection.md).
- A queued authorisation: an order you signed that Canary sends itself at the
  next regular session ([Protection and risk reduction](protection.md)).
- A cash sweep proposal, which buys a same-currency bill with idle cash or
  sells one ([Cash sweep](cash.md#cash-sweep)), and a currency conversion that
  repays a borrowed currency ([Cash](cash.md)).
- An exercise of a held option, only when it reduces or closes risk.
- An option strategy as one combination order: close, reduce or add whole
  units to one you hold, or open a debit vertical (`canary strategies`).
- A cancel of an order Canary placed (`canary order cancel ID`).

Exact syntax and flags are in the [CLI reference](../reference/cli.md#canary-order).

`--outside-rth` lets a limit order on a US stock work before the open and
after the close. Canary sends such an order only between 04:00 and 20:00 New
York on a session day (17:00 when the exchange closes early), and it ends at
20:00. At night, on a weekend or on a
holiday the preview is refused, because the broker would work the order in
the exchanges' night session, where trading is thin. A preview taken earlier
is refused the same way if the night has begun when you place it. The flag
is not accepted on a trailing stop.

A single order you preview and place yourself (`canary order`, or the
app's order form) is refused when it would take the cover from a short
option. If
you hold a spread, selling the bought leg on its own is refused, and so is
selling the shares under calls you have sold: the preview names the short
options it would leave uncovered. Close the legs together as one combination
order, or buy the short options back first. A long option counts as cover
for a short one of the same kind that expires no later. The same holds
for an order you queue for the open: it is refused when you queue it, and
checked again when it is sent. A trailing stop on your whole position is
refused when you arm it if it would sell shares that cover a call you have
sold; a stop on the shares that cover nothing is still offered. A stop or an
exit plan already armed is not held back by this rule.

Orders already working count. If a sale of the shares is resting at the
broker, the long call beside them is the only cover left, and selling it is
refused; the refusal says it counted the orders already working on the
name. An order that would add cover is never counted before it fills.

A stop Canary proposes on a stock is sized on the shares that cover no
short option. With 300 shares and one call sold against them, the stop is
for 200. When every share covers a sold call the row is shown blocked and
says why: buy the calls back, or close stock and calls together. A stop
already working at the broker is left as it is.

A regulatory or news halt, or a limit-up/limit-down pause, on a stock blocks
Canary's proposals for it until the halt lifts.

## Required authority

No order is accepted unless all of this holds:

- The config pins `[gateway].account`, `[gateway].client_id` and
  `[trading].mode` (`paper` or `live`). A missing or disabled mode means no
  order entry.
- The account, client id and mode that IBKR confirms match those pins. A
  pinned endpoint must match too.
- The order is inside the per-order limits in `[order_limits]` of
  `~/.config/ibkr/policies/risk-policy.toml`: a notional cap that scales with
  net liquidation value, an option contract cap, the stock-short and option
  sell-to-open permissions, and the longest maturity of a bond or bill buy
  ([Order limits](../understand/policy.md#order-limits), which also names the
  four kinds of order that pass the notional cap). While a key is
  missing, every order preview is refused with `order_risk_limit`; a missing
  `max_bond_maturity_years` refuses bond and bill buys only. The old
  `[trading]` keys `max_notional`, `max_option_contracts`, `allow_stock_short`
  and `allow_option_sell_to_open` are no longer read.
- The preview or proposal revision is the current one, the order journal is
  healthy, and `trading.freeze` is off.

`canary settings set trading.freeze=true`, typed at a terminal, blocks every
new order and every change to a working order at once. The freeze does not
block a cancel; any other blocker, such as a disabled mode, a mismatched
account or an unhealthy order journal, still refuses one. `=false` lifts it. An agent or a paired device cannot set it.

The repository carries an inert template,
[`examples/config.toml.trading`](https://github.com/osauer/canary/blob/main/examples/config.toml.trading).
Copy its `[gateway]` and `[trading]` tables into your
`~/.config/ibkr/config.toml`; do not replace a file that already has
settings. Check every pinned value, then start on a paper session:

```sh
canary restart
canary trading status
canary policy check
```

`canary trading status` reports the pins, the freeze, the order cap in force
and every blocker; in the standard build the blocker reads
`order_writes_unavailable`. It cannot authorise a trade.

## Trading permissions at IBKR

IBKR does not tell an application which products your account may trade.
Canary learns it from IBKR's answer to an order preview. `canary trading
status` shows one row per product class and `canary status` a `Broker access`
line.

- Futures are checked by Canary itself at each start and then daily, with a
  preview of one Micro E-mini S&P 500 contract at a price that cannot fill. No
  order is sent.
- Stocks, options and bonds are learned from your own previews. An accepted
  preview that opens a position shows the class enabled.
- An order that opens or adds to a position in a class IBKR refused is held
  with `broker_permission_not_enabled`. Reductions and closes are not held.
- After you enable a class at IBKR, run another opening preview in Canary. A
  preview that only reduces or closes does not clear the refusal.

## Protective put purchases

A put purchase is treated as protection only for shares still free to back
it. Canary counts long puts you hold and put purchases already working, and
subtracts working share sales, including stops. A pending stock purchase
creates no cover until it fills. When order or position evidence is missing
or conflicting, the purchase is judged as an ordinary addition. The order
caps and your confirmation apply either way.

## Bond orders

```text
canary order preview buy|sell ISIN|CUSIP FACE --type BOND|BILL --currency CCY
```

`FACE` is the nominal amount in the bond's currency, for example `25000` for
25,000 USD of a Treasury note. Canary finds the bond at IBKR, converts the
face into IBKR's order quantity, and prices a day limit order between the live
bid and ask inside the bond's trading hours. You cannot set a limit price,
trade outside hours or change a working bond order; cancel it and preview
again.

A buy is accepted only when an outside source confirms what the bond is:

| Bond | Confirmed by |
|---|---|
| US Treasury bill, note or bond | TreasuryDirect |
| A bond on the ECB's daily list of eligible assets | European Central Bank |
| UK gilt or Treasury bill, Government of Canada bond or bill | OpenFIGI; maturity and coupon must match IBKR's description |

Canary refuses these buys:

- inflation-linked bonds, floating-rate notes and asset-backed securities;
- a US-dollar corporate bond that is not on the ECB list;
- a bond maturing within seven days, or later than
  `[order_limits] max_bond_maturity_years` allows;
- a price at or above everything the bond still pays (100 plus its remaining
  coupons), because the yield would be zero or negative. TWS does not ask for
  its own negative-yield confirmation on API orders, so Canary checks this.

The value held against the order cap is the face times the price per 100,
plus up to one year of coupon for accrued interest. The buy preview shows the
bond, the confirming source, maturity, coupon, yield, duration and the cost of
a one-point rise in yields.

A sale sells only bonds you hold, never more than the held face less any sale
already working, and never opens a short position.

`canary positions` and `canary stress` show each bond's yield, duration and
the cost of a one-point rise in yields. No limit is set on those figures:
they neither warn nor block.

## Who placed an order

`canary orders open --json`, `canary orders history` and `canary order status
ID` show an `origin` for each order placed through Canary:

| Origin | Placed by |
|---|---|
| `human-tty` | You, at a terminal |
| `human-paired-device` | You, confirming on a paired device |
| `agent` | An agent session running the CLI on your instruction |
| `daemon-preauthorised` | Canary, for a row you pre-authorised, after its veto window |
| `daemon-owner-queued` | Canary, for a queued authorisation you signed |
| `desk-automatic` | Canary, for a proposal row Canary Desk picked under a standing automatic authority you gave |
| `daemon-protective-guard` | Canary, shrinking or cancelling one of its own stops, putting it back after the sale it made room for failed, or cancelling a buy whose attached stop IBKR refused |

An order with no origin was not placed through Canary. `canary orders open`
lists such orders, for example ones entered by hand in TWS, under `untracked`.
An empty `untracked` list means there are none only when `untracked_status`
is `current`.

An order that IBKR holds deactivated shows as `deactivated`. It stays
visible, blocks competing orders and does not count as active protection.
Canary does not activate or modify it; do that in TWS.

## Orders placed in TWS

Canary can cancel or change an order you entered by hand in TWS, but only
after you switch this on from a terminal:

```sh
canary settings set trading.tws_order_control.enabled=true
canary orders open                    # shows the order's permanent id
canary order tws-cancel PERM_ID
canary order tws-modify PERM_ID --quantity 60 --limit 149.50
```

- Any working order with a permanent id can be cancelled. Only a DAY limit
  order on a stock or ETF can be changed: to a new limit price and a quantity
  no larger than the current one and above what has filled.
- A change that raises the value left to fill must pass your order limits,
  the drawdown brake and the mandate, like an order you place through Canary.
  A change that keeps or lowers that value is not checked against them.
- The command prints the order's current terms and acts only if TWS still
  shows the same symbol, side, quantity, filled quantity, order type, limit
  price and time in force. A cancel passes `trading.freeze`; a change does
  not.
- Canary opens a second, short connection as TWS client id 0 to do this. From
  then on TWS shows the order as an API order for the rest of the TWS session.
- The live account stays locked until one request has succeeded on the paper
  account. Canary records that itself; `canary settings show` then reports
  the control as paper proven.

| Outcome | Meaning |
| --- | --- |
| `confirmed` | TWS confirmed the cancel or the new terms. |
| `pending` | TWS acknowledged the request without a final status. `canary orders open` settles it. |
| `refused` | Nothing changed. The reason is given; `tws_client0_busy` means another API client holds id 0 in TWS: close it and run again. |
| `uncertain` | The request may have reached TWS. Read `canary orders open` before deciding anything. Canary never retries it. |

## Exercise reconciliation

Canary exercises only options you hold, and blocks an exercise that would
open, increase or flip a position. The confirmation shows the resulting
position in the underlying.

Sending an exercise instruction does not prove that IBKR completed it. Until
the outcome is known, including after a timeout or restart, Canary blocks
another disposal of the same option and any order that would use the same
underlying shares. Unrelated contracts are not affected.

Read the pending requests and the broker evidence available for each:

```sh
canary opportunities exercises --json
```

After checking that the exact request completed in full, confirm it from an
interactive terminal:

```text
canary opportunities reconcile-exercise REQUEST_REF REVISION --evidence EVIDENCE_ID --confirm-complete --json
```

- The evidence is an imported IBKR Flex exercise record. Account, option,
  underlying and whole quantity must match, it must be dated after the
  request and not already used, and your current holdings must reflect the
  exercise.
- `--confirm-complete` is your statement that this exact request is fully
  resolved. Broker records alone do not prove which request moved the
  position.
- Reconciliation releases the block. It sends no order, exercise or
  cancellation to IBKR.
- Missing, partial or ambiguous evidence keeps a completed request blocked.
  Agents and MCP cannot run the command.

### An exercise IBKR refused

A refused exercise leaves no Flex record, so you release it yourself.
`exercises` shows IBKR's last message for the request. IBKR documents no code
that proves a refusal, and TWS can hold an accepted exercise until the
evening, so check in TWS that none of it is pending. Then run:

```text
canary opportunities reconcile-exercise REQUEST_REF REVISION --confirm-refused --json
```

Canary releases the option and the shares only while you hold both exactly as
you did when the exercise was sent. If either has changed, the request stays
blocked, because the change may be the exercise itself.

## Connection changes

Without a pinned port, Canary finds IB Gateway or TWS itself and may move to
the other after the connection has been lost for 30 seconds. The account IBKR
confirms, not the port, decides paper or live, and every pin and gate above
still applies. After a switch, preview again.

IBKR allows one login per user. When both IB Gateway and TWS run, the one
that signed in last holds the session. Quit the one you are not using.
