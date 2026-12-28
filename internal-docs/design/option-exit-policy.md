# Directional option exit policy

Canary proposes exits for the long options it holds. There are three: a loss
exit, an expiry close and a profit trail. Each one reaches the owner as a
proposal.

The feature is off by default (`[buckets.trailing_stop.options] enabled`). It
lives in the proposal engine, the option-exit evaluator and the protection
policy. The requirements behind it are in
[long-option-exits.md](long-option-exits.md).

## Contract

- Every row is a proposal. A proposal, a preview and a token are evidence,
  never permission.
- A sale needs the owner's confirmation of the exact order, or a
  pre-authorisation of its kind (see Decisions and change control). It must
  also pass every existing account, mode, freeze, journal and broker-write
  gate.
- This policy is not protection coverage.
- Every held option with a nonzero quantity is evaluated. A protection leg gets
  no exit row and is recorded as a hedge.
- Any other option that cannot be judged gets a blocked review row, with a
  typed blocker and a next step. It never reads as a 0% return.
- Missing, stale, delayed or one-sided evidence blocks. It is never treated as
  zero and never as a pass.
- V1 is long-only and works in whole contracts. `allow_short_profit_trail`
  stays false.
- Each leg gets one proposal, chosen in this order: loss exit, expiry close,
  profit trail.

| Exit | Fires when | Order | Number lives in |
|---|---|---|---|
| Loss exit (`option_loss_exit`) | The premium loss reaches the Rulebook act line. This holds up to and including expiry day. | Full close, DAY patient limit | Rulebook `exit_act_loss_pct` (default 60; watch `exit_watch_loss_pct`, 40) |
| Expiry close (`option_expiry_close`) | A standalone long option is in the money (at the money does not count) at or inside the Rulebook's expiry act level. | Full close, DAY patient limit | Rulebook `runway_act_dte` (default 7) |
| Profit trail (`trailing_stop`) | The gain reaches the arming line, or a high-water mark is carried, with at least `min_dte` days left. | Full-quantity `TRAIL LIMIT`, DAY, native percentage trail | `[buckets.trailing_stop.options]`: `profit_arm_gain_pct` 50, `default_pct` 30 within `min_pct` 20 and `max_pct` 50, `min_trail_abs` 0.10, `spread_multiple` 2, `locked_gain_pct` 5, `min_dte` 14 |

A patient limit is a limit order priced inside the spread, never at market
([long-option-exits.md](long-option-exits.md), LO-P3).

Every exit needs all of these:

- the regular options session;
- a live, fresh, two-sided quote bound to the exact contract;
- a spread within `max_spread_pct_of_mid` (25);
- a positive cost basis;
- a known expiry that has not passed.

The price used is the live bid, measured against the broker's average cost.

- The loss exit is not a resting stop. It promises no exit through a gap.
- There is no regime or VIX multiplier, because no replay evidence calibrates
  one.
- The initial trail stop, after rounding, must keep `locked_gain_pct` over
  cost. If it does not, the row is blocked.
- The trail measures from the higher of the fresh bid and the carried high
  water (the high-water mark: the highest value per share since the trail
  armed). If the bid reaches or passes that stop while the locked gain is
  kept, the row becomes a `profit_take`: a full close with a DAY patient limit.
- The option trail is DAY only. The stock bucket's GTC setting never flows
  into it ([protective-stop-guard.md](protective-stop-guard.md), "Trailing
  stop time in force").
- `waiting` means collection was put off because the session is known to be
  closed. A quote read that fails in an open session is blocked.

## Purpose: directional or hedge

An option's purpose is directional or hedge. Canary works out the purpose;
it is not declared. Not settling it with per-contract declarations is the
owner's choice.

- Legs of one right that point the same way are standalone. Only legs of
  opposite sign form a spread.
- A hedge-listed option is one on a symbol in the Rulebook's
  `hedge_symbols` list. `default_long_calls_directional` classifies
  ungrouped long calls and long puts that are not hedge-listed.
- A long call is a hedge only where it can cover a short stock position. A long
  put is a hedge only where it can cover a long stock position. The stock is
  the option's own underlying or, for a hedge-listed symbol, any such stock in
  the book.
- `default_index_puts_protection` keeps hedge-listed long puts as protection
  until a complete, current measurement of the whole book says `directional`.
  Borderline or unmeasurable evidence leaves them as a hedge. No rule decides
  by name.
- The preview follows the measured role too. No sale of a hedge-listed put is
  automatic.

The measurement needs, for the complete book in one unchanged position scope:
fresh model evidence for every option's exact contract, live stock prices and
explicit FX. A stock's price counts only while the stock's own market is open; a
quote that names no session is checked against the calendar. A measurement lives
20 seconds. An incomplete long book is never
read as "no long book". Preview and submit measure again.

An exact `directional_intents` record takes precedence where one exists. None
is required, and none is renewed automatically. An expired or conflicting
record blocks.

## Multi-leg units

A strategy, or an ambiguous underlying, is treated as one unit.
Canary compares the net premium paid with the net close value, applies the same
loss line, and manages a trail from the unit's high water.

- A unit that paid no net premium is blocked for review
  (`unit_long_premium_required`).
- A unit closes through `canary strategies close` or as one combo. The
  single-leg path refuses it (`strategy_workflow_required`).
- Units get no expiry close.
- Setting `independent_exit = true` on both exact long legs of an inferred pair
  of opposite rights makes Canary manage each leg's exit alone. It overrides no
  confirmed strategy lineage, guaranteed combo or other gate.

## Decisions and change control

These are decided:

- Separate mechanisms for loss and profit, a conservative hedge
  classification, and the numbers above.
- No automatic submission unless the owner lists `option_loss_exit` or
  `option_profit_trail` under `[authority].pre_authorised` and arms the
  standing authority on a device. Neither is listed by default. (See
  "Automatic sends" below.)
- The profit trail is the native percentage trail, with an explicit
  `limit_offset_abs = 0.05`. The loader refuses to enable option exits while
  that key is inherited or omitted.
- The loss exit keeps working until expiry. The expiry close closes
  in-the-money long options before expiry, so nothing is exercised by
  accident.
- The profit trail has a 14-day floor (`min_dte`). It stays armed from the
  peak, carrying a high-water mark the way units do.

Changing and rolling back:

- Only the owner changes a threshold, order shape, guardrail or intent record.
  Each change needs a higher protection `policy_version`.
- To roll back, disable the table. Orders already at the broker keep working.

Automatic sends:

- `option_loss_exit` and `option_profit_trail` may be listed under
  `[authority].pre_authorised`.
- The expiry close and the profit take are never placed automatically. Nor is
  a unit exit, or a sale of a hedge-listed put.
- An automatic send also needs the device-confirmed standing authority.
  Without it, the result is `automatic_trading_disarmed`.
- An automatic send waits out the veto window (`[authority] veto_window`,
  the time the owner has to stop it), unless the drawdown brake is latched.
- Desk submits a reviewed proposal as described in
  [desk-execution.md](desk-execution.md), "Prepared proposals". It never
  submits it as a rebuilt order.

## Residual risk accepted and open items

- A DAY close can stay unfilled, and it cannot cap an overnight move.
- A triggered `TRAIL LIMIT` can stay unfilled.
- An unfilled expiry close can still leave an option to be exercised.
- When the book evidence fails, every expiry close in that refresh is blocked.
- The measurement reads the book's stocks, options and currencies four at a
  time (`optionExitReadSlots`), about half a second each, inside its 20
  seconds. In the simulator, beside 5 options, 60 stock lines took 9 seconds
  and 100 took 18; 115 did not fit. A larger book stays unmeasured: its expiry
  closes are blocked and its index puts stay protection. A busy connection
  lowers the limit, because every request shares one message rate.
- The high water lives in the published proposal row. An unmeasured refresh, a
  daemon restart, or a change of cost basis or quantity drops it. It therefore
  does not survive the overnight close. Carrying it through closed sessions
  needs an owner decision.
- The owner has not approved a standing execution mandate for option exits.
- Proof pending: a read-only run in a live regular session, to check
  entitlement, collection time on a large book, and liquidity.
