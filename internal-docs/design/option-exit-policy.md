# Directional option exit policy

How Canary proposes exits for held long options: a loss exit, an expiry close
and a profit trail. For anyone changing the proposal engine, the option-exit
evaluator or the protection policy. State 2026-12-06 09:56 CET: built and
released (Canary 5ca14221); off by default
(`[buckets.trailing_stop.options] enabled`). The requirements behind these mechanics are
in [long-option-exits.md](long-option-exits.md).

## Contract

- Every row is a proposal. Proposal, preview and token are evidence, never
  permission: a sale needs the owner's confirmation of the exact order, or a
  pre-authorisation of its kind (Decisions and change control), and passes
  every existing account, mode, freeze, journal and broker-write gate.
  This policy is not protection coverage.
- Every nonzero held option is evaluated. A protection leg gets no exit row
  and is recorded as a hedge. Any other option that cannot be judged gets a
  blocked review row with a typed blocker and a next step; it never reads as
  a 0% return.
- Missing, stale, delayed or one-sided evidence blocks. It is never zero and
  never a pass.
- V1 is long-only, whole contracts; `allow_short_profit_trail` stays false.
  One proposal per leg, in this order: loss exit, expiry close, profit trail.

| Exit | Fires when | Order | Number lives in |
|---|---|---|---|
| Loss exit (`option_loss_exit`) | premium loss reaches the Rulebook act line, up to and including expiry day | full close, DAY patient limit | Rulebook `exit_act_loss_pct` (default 60; watch `exit_watch_loss_pct`, 40) |
| Expiry close (`option_expiry_close`) | a standalone long option is in the money (at the money is not) at or inside the Rulebook's expiry act level | full close, DAY patient limit | Rulebook `runway_act_dte` (default 7) |
| Profit trail (`trailing_stop`) | gain reaches the arming line, or a high-water mark is carried, with at least `min_dte` days left | full-quantity `TRAIL LIMIT`, DAY, native percentage trail | `[buckets.trailing_stop.options]`: `profit_arm_gain_pct` 50, `default_pct` 30 within `min_pct` 20 and `max_pct` 50, `min_trail_abs` 0.10, `spread_multiple` 2, `locked_gain_pct` 5, `min_dte` 14 |

- Every exit needs the regular options session, a live fresh two-sided quote
  bound to the exact contract, a spread within `max_spread_pct_of_mid` (25), a
  positive cost basis and a known expiry that has not passed. The price is the
  live bid against the broker's average cost.
- The loss exit is not a resting stop and promises no exit through a gap.
  There is no regime or VIX multiplier: no replay evidence calibrates one.
- The rounded initial trail stop must keep `locked_gain_pct` over cost, or the
  row is blocked. The trail measures from the higher of the fresh bid and the
  carried high water; a bid at or through that stop, with the locked gain
  kept, becomes a `profit_take`, a full DAY patient-limit close.
- The option trail is DAY only; the stock bucket's GTC never flows into it
  ([protection-trailing-stop-tif.md](protection-trailing-stop-tif.md)).
- `waiting` means collection was deferred in a known closed session; a quote
  read that fails in an open session is blocked.

## Purpose: directional or hedge

Purpose is derived, not declared (owner, 2026-09-18); the owner rejected
per-contract declarations as the way to settle it.

- Legs of one right pointing the same way are standalone; only
  opposite-signed legs form a spread.
- `default_long_calls_directional` classifies ungrouped long calls and long
  puts that are not hedge-listed. A long call is a hedge only where it can
  cover a short stock, a long put only where it can cover a long stock: its
  own underlying, or for a hedge-listed symbol any such stock in the book.
- `default_index_puts_protection` keeps hedge-listed long puts as protection
  until a complete current measurement of the whole book says `directional`.
  Borderline or unmeasurable evidence stays a hedge. There is no rule by name.
- The preview follows the measured role too (owner, 2026-11-14 06:18 CET,
  "No, measured role"). No sale of a hedge-listed put is automatic.
- The measurement needs fresh exact-contract model evidence for every option,
  live stock prices and explicit FX for the complete book in one unchanged
  position scope, and lives 20 seconds. An incomplete long book is never read
  as "no long book". Preview and submit measure again.
- An exact `directional_intents` record takes precedence where present. None
  is required or renewed automatically; an expired or conflicting one blocks.

## Multi-leg units

A strategy or an ambiguous underlying is one unit: net premium paid against
net close value, the same loss line, and a trail Canary manages from the
unit's high water. A unit that paid no net premium is blocked for review
(`unit_long_premium_required`). It closes through `canary strategies close` or as one combo;
the single-leg path refuses it (`strategy_workflow_required`). Units get no
expiry close. `independent_exit = true` on both exact long legs of an inferred
pair of opposite rights (operator, 2026-09-12) exit-manages each leg alone; it
overrides no confirmed strategy lineage, guaranteed combo or other gate.

## Decisions and change control

- Operator, 2026-08-12: separate loss and profit mechanisms, conservative
  hedge classification, no automatic submission, and the numbers above.
- Operator, 2026-08-13: the native percentage trail with an explicit
  `limit_offset_abs = 0.05`. The loader refuses to enable option exits while
  that key is inherited or omitted.
- Owner, 2026-09-28: "the loss exit keeps working until expiry, and a new
  proposal closes in-the-money long options before expiry, so nothing is
  exercised by accident. The profit trail keeps its 14-day floor." And: "keep
  it armed from the peak, carrying a high-water mark the way units do."
- Only the owner changes a threshold, order shape, guardrail or intent record,
  each with a higher protection `policy_version`. Roll back by disabling the
  table; orders already at the broker keep working.
- `option_loss_exit` and `option_profit_trail` may be listed under
  `[authority].pre_authorised`; the expiry close and the profit take are never
  placed automatically, and neither is a unit exit or a sale of a
  hedge-listed put. An automatic send also needs the device-confirmed
  standing authority (`automatic_trading_disarmed` without it) and waits the
  veto window unless the drawdown brake is latched. Desk submits a reviewed proposal through
  [prepared-proposals.md](prepared-proposals.md), never as a rebuilt order.

## Residual risk accepted and open items

- A DAY close can stay unfilled and cannot cap an overnight move; a triggered
  `TRAIL LIMIT` can stay unfilled; an unfilled expiry close can still leave an
  option to be exercised. A book-evidence failure blocks every expiry close of
  that refresh.
- The high water lives in the published proposal row. An unmeasured refresh,
  a daemon restart or a change of cost basis or quantity drops it, so it does
  not survive the overnight close. Carrying it through closed sessions needs
  an owner decision.
- Open as recorded in 2026-09: the owner has not approved a standing
  execution mandate for option exits, and a read-only check in a live regular session (entitlement,
  collection time on a large book, liquidity) is not recorded as done.
