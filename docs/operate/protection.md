# Protection and risk reduction

Updated: 2026-12-30 10:52 CET

After this page you can read Canary's proposals to close or reduce a position,
place one, cut a holding or the whole book by a percentage, and decide whether
the daemon may place a bounded set of protective orders itself.

- Proposals are advice. The standard `canary` binary cannot place an order
  and stages none for a proposal: every submit is refused with
  `trading_disabled` before anything is sent. Placing needs the [trading build](orders.md).
- In a trading build, an order goes out only for the exact proposal and
  revision you name, after its own fresh preview.
- The daemon places an order on its own only for a bucket (a category of
  proposal, such as trailing stops) you listed in the policy file, and only
  while a standing authority you signed on a paired device stands
  ([Pre-authorised buckets](#pre-authorised-buckets)). The wider authority,
  Fully armed, also covers the buys of a strategy you set live. Installing or
  updating Canary enables none of this.
- Four more things leave without a fresh instruction: an order you signed in
  advance ([Queued authorisations](#queued-authorisations)), Canary
  shrinking or cancelling a stop it placed itself
  ([Protective stop exemption and guard](#protective-stop-exemption-and-guard)),
  Canary putting such a stop back when the sale it made room for failed
  ([When a sale fails after its stop was changed](#when-a-sale-fails-after-its-stop-was-changed)),
  and Canary cancelling a buy when IBKR refused the stop attached to it and
  never confirmed the buy.

For an exit Canary does not model, use TWS.

## Commands

| Command | Reaches the broker | Use it for |
|---|---|---|
| `canary proposals status` | no | which buckets are pre-authorised, pending counts, buckets waiting for an arming |
| `canary proposals list` | no | the current proposals, blocked rows included; `--details` adds the reasons |
| `canary proposals refresh` | no | rebuild the set on fresh positions and quotes |
| `canary proposals preview KEY REVISION` | no | the broker's WhatIf verdict and a preview token |
| `canary proposals submit KEY REVISION` | yes | place that one order |
| `canary proposals reduce SYMBOL --percent N` | only with `--submit` | a partial close you size yourself ([Reduce by a percentage](#reduce-by-a-percentage)) |
| `canary proposals request-stop SYMBOL` | no | stage a trailing-stop proposal for one stock or ETF holding without a stop; it clears an earlier `ignore` for that stop |
| `canary proposals ignore KEY [REVISION]` | no | record that you do not want a proposal |
| `canary proposals veto KEY` | no | stop a pending pre-authorised order; a person only, agents are refused |
| `canary proposals queue prepare\|arm\|list\|status\|cancel` | the daemon sends an armed record in its window | carry an order you signed to the next session ([Queued authorisations](#queued-authorisations)) |
| `canary locks lock\|unlock SYMBOL` | no | keep a name out of bulk and automatic cuts ([Keep list](#keep-list)) |
| `canary mandate` | no | the loss measure, the loss room and any forced reduction |

`canary proposals` alone runs `list`. Every flag is in the
[CLI reference](../reference/cli.md); `--json` on any command gives the full
fields.

## Proposals close or reduce only

The daemon builds the proposals from current positions, the protection policy
file and market events. A protection proposal cannot open, increase or flip a
position. The submit path checks this twice, against the proposal's own
position effect and against the preview's, and refuses on either.
`[authority].auto_submit` must be `false`; the policy file fails validation
otherwise.

Each bucket is switched on in the protection policy file, except the forced
reduction, which runs whenever the risk policy has a `[mandate]` table.
`canary policy ensure` writes the files; the keys are in the
[configuration reference](../reference/config.md).

| Bucket | What it proposes |
|---|---|
| `trailing_stop` | A broker-side trailing stop on a stock or ETF. It is a DAY order unless you set `tif = "GTC"` under `[buckets.trailing_stop]`; a DAY stop expires at the close and does not cover the overnight gap. The proposal states which you get. |
| `option_loss_exit` | A full DAY limit close of a standalone long option once its loss on premium paid reaches the Rulebook's loss line. It is not a resting stop: it may stay unfilled while the loss grows. |
| `option_profit_trail` | A DAY trailing limit on a standalone long option once its gain reaches `profit_arm_gain_pct` under `[buckets.trailing_stop.options]` in the protection policy. |
| `option_expiry_close` | A DAY limit close of an in-the-money standalone long option near expiry, so nothing is exercised by accident. Never pre-authorised. |
| `theta_hygiene` | Closing an option whose remaining value is mostly time value. |
| `risk_reduction` | Trimming an issuer whose worst-case loss reached the Rulebook's act level back to its watch level, and selling index puts that have outgrown the book back to the top of the hedge band. |
| `budget_reduction` | Bringing long option premium back inside caps you write ([Budget reduction](#budget-reduction)). |
| `mandate_reduction` | Cutting the book back under the mandate's loss room ([Forced reduction](#forced-reduction)). |
| `strategy_exit` | Closing a multi-leg position as one unit. The row names its route, `canary strategies close ID REVISION`, and places nothing itself. |

Rules that apply across buckets:

- **A sale of a put on a hedge-listed index is never pre-authorised.** It
  waits for your confirmation, whichever bucket proposes it.
- **A multi-leg position trades as whole units.** A row for one leg is blocked
  with `strategy_workflow_required` and names the strategy's close or
  reduction, because selling one leg can leave the other uncovered.
  `proposals preview`, `submit` and `reduce` refuse such a leg the same way.
  `canary strategies list` shows the groups Canary recognises.
- **No proposal and no pre-authorised bucket adds to a position.**
  `canary strategies add` buys more units only from the command line, from a
  preview you confirm.
- **Which options get an exit.** A standalone long call, or a long put off
  the hedge list, is treated as directional unless it covers a stock holding
  (`default_long_calls_directional`). Hedge-listed index puts are treated as
  protection (`default_index_puts_protection`) and get no exit row. A
  declaration you wrote for an exact contract takes precedence. Any other
  contract, such as a short option, stays yours to review.
- **One row per contract.** When several buckets would sell the same contract,
  one row carries every reason, sized to the largest single requirement and
  never the sum. The others are listed as `covered_by_proposal`.
- **A working order blocks a second sale.** While any order on the same
  contract and side works at the broker, whoever placed it, trims and exits
  for it are blocked (`existing_reduction_order`,
  `existing_option_exit_order`) until it fills or is cancelled.

The cash sweep and currency leveling are cash management with their own
`[cash]` policy section and authority; see [Cash management](cash.md).

### Budget reduction

This bucket sells long option premium that exceeds caps you set. Options held
as protection (hedge-listed index puts, a put over a long stock of the same
underlying, a call over a short one) are never counted and never sold. The
caps have no default: until you write them the bucket stays off and reports
`needs_your_number`, naming the missing keys.

```toml
[buckets.budget_reduction]
enabled = true
mode = "shadow"                            # shadow (default) or active
premium_at_risk_pct_of_risk_capital = 40   # example, not a recommendation
per_line_pct_of_risk_capital = 15          # one line; at most the total
max_order_notional = 10000                 # one order
```

Raise `policy_version` when you edit the file. The percentages are shares of
`capital.declared_risk_capital` in the risk policy. On this basis rows appear
only while the risk policy's drawdown brake is engaged; the `budget_reduction`
status in `canary proposals list --details` names what is missing otherwise.

Set `basis = "rulebook"` and leave out the two percentages to measure against
the Rulebook's per-position and premium-budget limits as shares of net
liquidation value instead. That basis does not wait for the drawdown brake.
If the Rulebook file still holds Canary's defaults, every row says so.

In `mode = "shadow"` rows are listed and marked shadow; `preview` and `submit`
refuse them with `shadow_mode`, and the daemon never places them. In
`mode = "active"` they are ordinary proposals under every gate.

A line above its cap is cut to the cap in whole contracts. Then lines are cut,
ranked by the open Rulebook rules the sale relieves, then time value, then
unrealised loss, until the total is inside its cap. `max_order_notional`
bounds each order; the next refresh measures what is left.

### Forced reduction

With a `[mandate]` table in the risk policy, the daemon compares the book's
loss measure with the loss room the mandate still allows; both are defined
under [Mandate](../understand/concepts.md#mandate) and shown by
`canary mandate`. When the measure passes the room, `mandate_reduction` rows
propose the cuts that bring it back.

- **Trigger.** The daemon evaluates the mandate in the background. Two
  consecutive background verdicts of `reduce`, five to fifteen minutes apart,
  start the reduction. Until the second, the status reads `watching`. A
  verdict you request with `canary mandate` never counts.
- **Size.** Every verdict sizes the cuts afresh: the smallest whole steps that
  take the loss measure to 95% of the loss room and every name back under its
  gap cap. In-the-money long options within three sessions of expiry whose
  exercise would push the book over are cut first, then names over their gap
  cap, then whatever gives the cheapest relief: the most loss removed for the
  market value given up, so far out-of-the-money options go before
  longer-dated ones and options before shares. A held index hedge the book no
  longer needs is bought back in a row of its own. Each order is held to the order caps in force; the rest waits for
  the next cycle. At the maximum loss the room is zero: after the same two
  verdicts the batch cuts the book down to what it never sells.
- **What it never does.** It never buys back a short option and never sells
  the shares that cover one; the status names such a position for you. It
  never cuts shares below what long puts on them would deliver at exercise.
  It never sells a hedge-listed long put or other protection. It never sells a
  name on your keep list. A short index hedge never makes it sell. It never
  cancels an order already at the broker when the breach ends.
- **Who places.** The rows wait for you unless `mandate_reduction` is
  pre-authorised and an arming stands; then each row waits its full veto
  window first.
- **Price.** A cut the daemon places is a limit between the mid and the bid.
  If it has not filled after `[mandate.reduction] unfilled_step_after_minutes`,
  the limit moves to the current bid, at most `unfilled_steps` times and never
  below the worst price the order was placed under. Orders you confirmed
  yourself are never re-priced.
- **End.** A verdict inside the room withdraws the rows. An unknown verdict,
  or a book that changed since the verdict, holds them unsent and says why.

## Reduce by a percentage

`canary proposals reduce` is your own partial close, separate from the
buckets. It previews unless you pass `--submit`.

```sh
canary proposals reduce SYMBOL --percent 25                      # preview one holding
canary proposals reduce --portfolio --percent 25 --plan        # size a book-wide cut, no broker preview
canary proposals reduce --portfolio --percent 25               # preview each leg
canary proposals reduce SYMBOL --submit --preview-token TOKEN    # place the reviewed terms
```

`--percent` takes 1 to 100. Under `--portfolio`, `--mode net` (the default)
removes that share of the book's net delta, `--mode longs` sells that share of
every long-delta line and keeps shorts and long puts, and `--mode all` cuts
every line, buying back shorts. `--sector` and `--min-beta` narrow a `longs`
or `all` sweep. A `--plan` scores the cut against an index fall, an index
rise, the mandate's loss room and the quoted spread cost; it cannot be
submitted.

A preview returns, for each order, a signed token and the exact terms it
binds: contract, side, quantity, limit, time in force and the worst price.
`--submit --preview-token TOKEN` places those terms without re-sizing or
re-pricing; under `--portfolio` pass one token per leg, and a refused leg does
not hold the others. When another fill changes the portfolio before a leg is
sent, the leg waits for the other legs and is then checked afresh against every
gate and the broker's WhatIf. It goes out at exactly the reviewed terms, or is
refused; its result says `"sent_on": "recheck"`. This repeats until the leg is
sent or refused for another reason, the basket's two minutes or the review run
out, or nothing moves any more. The daemon sends nothing when:

- the token is expired or was already used (`token_consumed`);
- the position no longer holds the reviewed quantity (`position_changed`; the
  order is never shrunk to fit);
- the market is beyond the reviewed worst price (`beyond_worst_price`);
- another Canary sale of the line went out meanwhile
  (`reduce_already_working`); orders entered by hand in TWS are not counted;
- any order gate refuses.

The order is a DAY limit set a small allowance through the bid for a sale or
the ask for a purchase (`[order_limits].reduce_allowance_pct`,
`reduce_option_allowance_pct`), so it can fill at once. A result of
`submit_unclear` means the order may have reached the broker: check
`canary orders open` before doing anything else. `--request-ref REF` names a
submission, and a retry with the same reference never sends twice.
`--submit` without a token previews and places in one call; use it only when
you do not need to review the terms first.

### Index hedge

`canary proposals reduce --portfolio --mode hedge --plan` sizes a sale of
Micro E-mini S&P 500 futures that leaves the book about even in the mandate's
index fall, rounded toward less hedge. Without `--plan` it previews the sale
and returns a token. You place it yourself with `--portfolio --submit
--preview-token TOKEN`; Canary never sells a hedge on its own.

- Placing needs `[mandate.index_hedge] max_contracts` in the risk policy.
  Without it the sale is refused (`index_hedge_unplaceable`), and a sale past
  the cap is refused, not resized (`index_hedge_over_max`).
- A sale that would pass neutral, or make an index rise a loss, is refused
  (`index_hedge_past_neutral`, `index_hedge_rise_loss`).
- The cap bounds contracts, not loss. A short future loses without limit if
  the index rises while your holdings do not follow it.
- You roll the hedge by hand; the plan's `roll_due` and `hedge_not_needed`
  flags trigger no order.
- Buy a hedge back with `canary proposals reduce --con-id ID --percent N
  --include-hedges`. The one hedge order the daemon can place itself is a
  buy-back of contracts past neutral during a mandate breach, as a
  `mandate_reduction` row under the arming and its veto window.

### Keep list

`canary locks lock SYMBOL --role hedge|core` keeps every contract of that
underlying out of every portfolio sweep, the forced reduction and the budget
reduction. `canary locks unlock SYMBOL` removes it and `canary locks list`
shows the list. A lock places and cancels no order. A single-holding
`canary proposals reduce SYMBOL` still works on a locked name. If the list
cannot be read, automatic reductions wait.

## Blocked rows

A blocked row carries a code, a message and an action line that names the next
step. It means Canary will not act on evidence it cannot trust: an active
trading halt or volatility pause on the symbol, a stale quote
(`fresh_option_quote_required`), a quantity beyond the position
(`quantity_outside_position`), or a revision older than the row's current one
(`stale_revision`; list again and use the new revision).

## When a stop no longer matches its position

If a position shrinks or closes while a protective order still works, the
order would open the opposite position when triggered. `canary orders open`
marks it `position_mismatch`: `short_entry_full` means cancel it, and
`short_entry_excess` means reduce it to `reduce_to_quantity`. `canary
positions` shows the holding as `reconcile_required` and does not count that
order as protection. Canary corrects stops it placed itself (next section).
An order you placed by hand in TWS is reported and left alone.

## Protective stop exemption and guard

A stop on a whole stock position is usually larger than the order cap, and a
stock sale is otherwise checked as a possible short. A stock or ETF sell stop
is exempt from both checks when the position is long, the stop sells no more
than is held, and the broker's complete open-order list shows no other working
sell that together with it would exceed the holding. If the open orders cannot
be read, the exemption does not apply and the stop is refused.

Because a GTC stop outlives a later sale, the daemon checks each working sell
stop it placed against the current position. At zero or short it cancels the
stop; below the stop's quantity it shrinks the stop and keeps its trail and
price terms. It acts only on a complete position and open-order read, and only
when two checks at least 20 seconds apart agree. With trading disabled or the
broker link down it does nothing. Under `trading.freeze` a shrink waits. The
freeze does not hold a cancel; every other check on a broker write still
applies to it.

Two orders Canary placed never sell the same shares twice: a sale through
Canary beside its own stop is linked to it in a broker one-cancels-all group,
or the stop is shrunk or cancelled first; if neither can be confirmed, the sale
is refused.

What remains uncovered: while the daemon is not running, nothing follows a
sale made by hand, and a hand sale beside a Canary stop can sell the line
twice until the guard has run.

### When a sale fails after its stop was changed

When Canary shrank or cancelled its own trailing stop to make room for a sale,
and the sale then fails, Canary puts the stop back. A sale has failed when it
provably never left Canary, or when the broker rejected it, also after part of
it was sold.

- **Same protection.** A shrunk stop grows back as the same order. A cancelled
  one is placed again with its trail, time in force and trigger, in a new
  one-cancels-all group of its own, never lower than the price it had reached.
- **Only what is uncovered.** The stop covers at most what you still hold and
  no other working sell order already covers.
- **Only when it is proven.** Canary first reads the order journal, the
  broker's open orders, the day's executions and your position again. While the
  sale may still work or its outcome is unknown, no stop is placed.
- **Once.** Canary sends one order for each stop, and sends no second one
  whatever becomes of it. What the stop was is saved before it is changed, so
  after a restart the daemon finishes the job or says why it cannot.
- **Never through the market.** If the price has already fallen to or below the
  level where a cancelled stop stood, a new stop would sell at once. Canary
  sends nothing and tells you so. Without a current price it waits.
- **Under the same gates.** Account, client ID, mode, a lock on the name
  against automatic orders and `trading.freeze` all apply. Under the freeze the
  stop waits, and comes back if you lift the freeze the same day.

Until the stop is back you are told how many shares are without it, the price
it stood at and the reason: in the sale's own error when the request is still
open, in the daemon log, in the decision log as `protective_oca.restore`, and
on the holding's protection row in the app and in `canary positions --json`, as
`stop_not_restored`. The plain `canary positions` output counts the holding as
unprotected or partly protected without the reason. Canary keeps looking until
the day of the sale ends. After that, or when the stop cannot be placed, the
report says so and asks you to place a stop yourself.

In two cases Canary does not put the stop back and only tells you:

- You cancelled the sale, or its day ended. That sale did not fail.
- The stop was the fixed one attached to a purchase. Canary can neither enlarge
  it nor place one on its own.

A stop the price has already reached, or one the broker refuses, does not come
back either.

## Pre-authorised buckets

`[authority].pre_authorised` in the protection policy file is empty by
default. Only your own edit, with a higher `policy_version`, lists a bucket:
`trailing_stop`, `option_loss_exit`, `option_profit_trail`, `budget_reduction`
or `mandate_reduction`. The cash sweep is listed separately under
`[cash] pre_authorised`; currency leveling never is.

The list says what may go. The arming lets the daemon act on it:

- The daemon places nothing itself until a standing authority, Protection or
  Fully armed, is signed on a paired device. The signer is Canary Desk, a
  private project. In an install without it nothing is armed and every row
  waits for you; `canary proposals status` names the waiting buckets.
- Protection covers protective orders and reductions. Fully armed also lets
  Canary Desk send buys that add risk. During a mandate breach Fully armed is
  held at Protection until you confirm it again.
- Each row waits `veto_window` (default `"30m"`, minimum five minutes) after
  the daemon records its alert, not after your phone shows it. `canary
  proposals veto KEY`, or the paired app, stops that revision. Arming starts a
  full window for every row; disarming ends every running one and leaves
  orders already at the broker in place.
- List a bucket only once the `Phone push` row of `canary status` reads
  `working`; `canary app push-test` checks the channel
  ([the paired app](app.md)).
- The push names the bucket and the wait, never a symbol or a quantity. Read
  the row itself with `canary proposals list` or in the app.
- With the drawdown brake latched, stops and option exits may go without
  waiting the window. Budget reductions, the forced reduction and the cash
  sweep always wait it in full.
- Every submission still passes the build, account, mode, freeze, preview and
  broker gates. One refused by `trading.freeze` is sent once after you lift
  the freeze, if its revision is still current. An unclear outcome is never
  retried.

### After a restart

The daemon can stop while it is placing one of these orders. The next start
settles that order from the order journal, which holds every attempt before
its first byte leaves:

| The first attempt | What happens |
|---|---|
| Reached the broker | It counts as placed. |
| May have left | Never sent again. The row says the outcome is unknown; check it against the broker's statement. |
| Proven not sent, and it protects or reduces | Sent once more, if everything below holds. |
| Proven not sent, any other order (the cash sweep) | Not sent again. |

The one further attempt is an ordinary submission: a fresh quote, preview and
quantity, and the policy, arming, freeze, limit, session and mandate checks. A
forced reduction gets price bounds for the fresh row. While it waits, the row
says the order was not sent before the restart and goes once more, and your
veto stops it.

- **It waits** while the order journal, the broker's open orders or the
  broker's executions of today cannot be read, while the row is blocked, while
  trading is frozen, and while a hand order holds it.
- **It ends for good** when the revision changed, the row is gone, the
  authority was disarmed or armed again, or the day of the first attempt is
  over. A new revision starts its own notice and window.
- **It ends for good** when the proof has a gap: the journal does not hold the
  order's preview, or the broker reports the order itself, or an order of
  Canary's own connection that the journal does not hold.
- **It happens once.** Canary records that the attempt is used before it sends
  it. If the daemon stops again in between, that attempt is lost, and the
  order is never tried a third time.

### Queued authorisations

A queued authorisation carries one order you signed to the next regular
session, so it can go out at the open without you.

```sh
canary proposals queue prepare KEY REVISION --json   # fix the terms; sends nothing
canary proposals queue list
canary proposals queue cancel QUEUE_ID               # or --all
```

`prepare` fixes one contract and side, a maximum quantity, a limit, a worst
price and a one-hour send window after the open. The record must then be
armed within ten minutes with your signature from a paired device, which
Canary Desk supplies. Inside the window the daemon sends the order after
every gate a manual submit passes. If the daemon or the broker link is down
for the window, nothing trades.
