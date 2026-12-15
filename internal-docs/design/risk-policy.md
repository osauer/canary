# Risk Constitution (risk-policy.toml)

The risk constitution is the owner's file of capital numbers and per-order
limits, `~/.config/ibkr/policies/risk-policy.toml`, and the daemon logic that
judges orders and drawdown against it. This page is for anyone changing a gate,
a key or a reader of `canary policy`. The owner-facing guide is
[docs/docs/understand/risk-policy.md](../../docs/docs/understand/risk-policy.md).

State, checked against the code 2026-12-06 10:13 CET: built. Four parts of this
file refuse orders: `[order_limits]` (`order_risk_limit`, since 2026-10-05),
the drawdown brake's block tier (`drawdown_brake`, since 2026-10-09), the
optional `[mandate]` (`mandate_budget`, `mandate_premium`;
[mandate-risk-budget.md](mandate-risk-budget.md)) and the optional
`[position_add]` stock admission ([position-add.md](position-add.md)). The
warn tier and the `capital_drawdown` preview warning are advisory.

## Contract

- The file is the only authority over personal capital numbers. Code owns the
  schema, validation, calculation and the invariants no key can change. The
  daemon owns observed and derived state (peak, latch, flows, overrides) in
  `daemon.db` (`risk_capital` document, `capital_events`,
  `risk_policy_events`). There is no file fallback for that state.
- Capital amounts, drawdown thresholds, exception-duration caps and
  reconciliation tolerances are unapproved until the owner writes them. A
  missing required key reads `unapproved`; no code value stands in. Optional
  cadence keys have documented defaults.
- Unknown keys are rejected. A change needs a raised `policy_version`. On a
  bad file the last good policy stays in force. A missing file is `absent`.
- `unapproved`, `unknown`, stale and unreconciled are distinct disclosed
  states. Missing data never renders ok.
- The gates here only refuse. No key or override can authorise an order or
  relax the freeze, account, route or client pins, WhatIf, preview tokens,
  journal integrity or agent-origin gating; the schema has no key for them.
- Policy writes (capital event, override, drawdown reset, peak correction) are
  accepted from human origin only: a terminal or the paired device
  (`originIsHuman`). Agent sessions read. Desk's console can grant one
  override, `mandate.vol_target_pct`, on a device signature Canary verifies
  (`internal/daemon/desk_override.go`); every other override is granted from
  a human origin.
- Policy identity is the fingerprint `risk-constitution-fp-v1`
  (`rpc.RiskPolicyResult.PolicyFingerprint`), carried on governance events.

## Approved decisions (2026-07-12)

Other documents cite these numbers.

1. **Capital anchor.** A protected equity floor inside the account. Wealth
   outside the account is not observable and is not the anchor.
2. **Effective risk capital** = min(declared_risk_capital, equity −
   protected_floor). Buying power is never the risk budget.
3. **No auto-increase.** Deposits, profits and live events never raise
   declared risk capital; only a fingerprinted policy revision does. The
   mandate departs from this on purpose
   ([mandate-risk-budget.md](mandate-risk-budget.md)).
4. **Drawdown ladder.** Two tiers, each a percent of declared risk capital
   consumed from the cash-flow-adjusted equity peak.
   - Warn is advisory and clears itself.
   - Block is a hard gate (owner, 2026-10-09 18:46 CEST: "an active brake is
     and should be a block"). A latched or breached block tier refuses every
     risk-adding order at preview, at admission and at the final wire guard,
     with blocker `drawdown_brake`. Reductions, closes, cancels and
     hedge-classified entries stay exempt. `block_enforcement` accepts only
     `hard` or absent; `shadow` and `advisory` are refused.
   - While a `[mandate]` is active the peak is the mandate's confirmed
     high-water mark, bounded above by the brake's own stored peak (owner,
     2026-11-22 09:48 CET: "align the canary brake"). A change of the peak in
     use is journaled as `brake_peak_source_changed`. Consumed stays a share
     of the hand-written `declared_risk_capital`.
5. **Resumption (operator decisions 2026-09-23).** `drawdown.release =
   "manual"` is the default when the key is absent (amended 2026-09-23 22:45
   CEST): only a journaled human `reset-drawdown` clears a confirmed latch, so
   an upgrade never releases a brake. With `"automatic"` the brake releases on
   a fresh same-account equity reading strictly below the block threshold,
   with policy active, base currency matching and the equity and reconcile
   clocks current. Missing, stale, future or out-of-order evidence never
   releases it. A failed commit keeps the brake.
6. **Exceptions.** A one-shot override is human-only, names one control, has
   a reason and a hard expiry bounded by `override.max_duration_hours`, and is
   journaled with the fingerprint. A durable change is a revision.
7. **Stale or unreconciled data.** The warn tier reads unknown and says so.
   The block tier refuses risk-adding orders on stale equity or reconcile
   evidence, an unseeded ladder or other missing capital evidence, because
   the brake cannot be shown released.
8. **Cadence.** Brief viewing and clean monthly evidence are automated, never
   human attestations. Only exceptional repair returns to the owner.
9. **Sibling pins (operator decisions 2026-08-14/15).** A changed sibling
   policy is bookkeeping by default; human surfaces show pins only when a live
   identity is unreadable. `inventory.require_signoff = true` restores the
   strict posture.

## Capital state

- Adjusted equity is equity minus cumulative flows; the peak tracks adjusted
  equity, so a deposit is not a peak and a withdrawal is not a drawdown.
- Statement-confirmed flows are the authoritative flow input (v3, 2026-07-18).
  A declared capital event is a provisional bridge for the fetch lag. Peak
  corrections key off statement value dates, once per line.
- Reconcile evidence is a human sign-off against a resolved `canary recon`
  report, or an automatic extension from a clean, fresh report within the
  `[recon]` tolerances, journaled with origin `daemon-auto`
  ([post-trade-truth.md](post-trade-truth.md)).
- Two-stage latch (operator sign-off 2026-08-10): a block latch is provisional
  until statement coverage reaches the latch day, then is journaled once as
  `drawdown_latch_dissolved` or `drawdown_latch_promoted`.

## Order limits (owner decision 2026-10-05 19:56 CEST)

The per-order gates are risk limits and live in `[order_limits]`, not in
`config.toml` `[trading]` or runtime settings.

- Keys: `max_order_floor_base`, `max_order_pct_nlv`, `max_order_ceiling_base`,
  `max_option_contracts`, `allow_stock_short`, `allow_option_sell_to_open`,
  `max_bond_maturity_years`, and the optional reduction pricing allowances
  `reduce_allowance_pct` and `reduce_option_allowance_pct`, and the staging
  caps `max_staged_waiting` and `max_staged_per_day`, which judge order
  staging only (owner decision 2026-12-15 09:43 CET;
  [order-staging.md](order-staging.md)) (`internal/risk/order_limits.go`).
- Cap in force = min(ceiling, max(floor, pct / 100 × NLV)).
- The numbers are read from the file only. Compiled values exist to be written
  into the file by `canary policy ensure`; a written key is never changed. A
  missing key, table or constitution refuses every order preview with
  `order_risk_limit` naming the key. This is the one control where absence
  fails closed.
- NLV is the last current read of the selected account in base currency, at
  most 15 minutes old. Older, missing, other-account or other-currency
  readings bind the floor. A `capital.base_currency` that differs from the
  account's refuses every order.
- The gate runs at preview, at admission and at the final wire guard
  (`validateOrderRiskAuthority`). Proposal readiness uses the same evaluation.
- Exempt from the cap in force: a protective stock stop within the long
  position ([protective-stop-guard.md](protective-stop-guard.md)); a
  same-currency sweep bill within the sweep's own cap, when `[cash.sweep]
  bills_exempt_from_trading_max_notional = true`
  ([cash-sweep.md](cash-sweep.md)); the index hedge future that passes its
  own rule ([index-hedge.md](index-hedge.md)); a delta-reducing exit (below).
- Exception path: `canary policy override --control
  order_limits.max_order_floor_base --reason ... --hours N` lifts the floor to
  the ceiling until it expires. It carries no value. No other `[order_limits]`
  key accepts an override. `mandate.vol_target_pct` takes one the same way
  (owner decision 2026-10-23 18:22 CEST); no other `[mandate]` key does.
- Bond maturity (owner decision 2026-10-06 20:17 CEST, "30 years"):
  `max_bond_maturity_years` is the longest time to maturity of a bond or bill
  buy. Sells are never judged by it. While the key is missing only bond and
  bill buys are refused (owner decision 2026-10-07 08:27 CEST).
- The retired `[trading]` keys stay parseable and are never read for a
  decision; `policy check` warns `retired_trading_gate` while one differs.

## Presets and Desk's order-cap saves (owner decisions 2026-10-07 08:30 and 08:33 CEST)

Three presets size the `[cash.sweep]` reserve pair and three keys here
(`max_order_floor_base`, `max_order_pct_nlv`, `max_option_contracts`).
Balanced is the compiled defaults; the values live in
`internal/daemon/cash_policy_presets.go`. The ceiling, the permissions and the
bond maturity are in no preset. `Custom` is derived by value, never stored.

- Desk is the one write path (`policy.cash.check`, `policy.cash.apply`); the
  files stay editable by hand. `canary policy preset` is not built.
- A change to any cap key, in either direction, needs a device confirmation
  that Canary verifies itself against the public key the owner pinned by hand
  under `[desk_device]`. An unsigned envelope, an unknown key or a broken
  chain is refused with `confirmation_unverifiable` and nothing is written.
- The constitution is written first, then the protection file. A failure in
  between is reported as a partial save; nothing is rolled back.
- Each revision is journaled as `order_limits_revision` in
  `risk_policy_events`.
- `canary policy ensure --apply-plan` refuses while a daemon holds the
  instance lock.
- What still bounds risk under Aggressive, the only preset that loosens: the
  ceiling, every other gate, the owner's approval of every order, and the
  device for every cap change.

## Delta-reducing exits (owner decision 2026-10-07 08:13 CEST; open questions decided 09:51 CEST)

Owner: "tighter order cap must not block exits if they reduce delta." The
code is `internal/daemon/delta_reduction.go`.

- **The rule.** An order passes the notional cap and the option-contract cap
  when it only closes or shrinks an existing position (never opens, adds or
  flips) and lowers the absolute net delta of both its underlying and the
  whole book ("Both", 2026-10-07 09:51 CEST). Deltas are the ones the
  daemon's risk verdicts use (`positionDollarDelta` × `positionBaseRate`).
- **Fail closed.** A stale row, a missing delta, spot or FX rate, a read that
  is not current or is for another account, or any unmeasured line in the
  book keeps the cap, and the refusal names the reason. Bills, bonds and
  conversions count as zero, as does a zero-value stock row.
- **Protection is left out of the book** (owner decision 2026-11-13 12:27
  CET, "Leave protection out"): the book's net delta excludes hedge-listed
  long puts, unless the order sells one, which is judged against the whole
  book.
- **A held index future counts in the book** at its contract value (owner
  decision 2026-11-14 05:45 CET, "Measure it, same test"). Any other
  non-equity row among the stocks is unmeasured and keeps the cap.
- **Uncovered short legs keep the cap** ("Keep the cap", 2026-10-07 09:51
  CEST). After the order, short calls need long shares or long calls, and
  short puts need short shares or long puts. A long option covers a short one
  of the same right only if it expires on or after it ("Expires no earlier",
  2026-10-07 12:28 CEST). Closing a spread as one combo passes.
- **Stops and working orders respect the cover** (owner decision 2026-12-06
  20:48 CET, "yes to both", on an outside review; written 2026-12-06 21:04 CET). Three parts,
  all on the cover count above (`deltaCoverage`):
  a stock trailing-stop proposal is sized on the shares that cover no short
  option, and a line covered whole gets a blocked row
  (`shares_cover_short_options`, `sharesCoveringShortOptions`); the
  protective-exit exemption from the notional cap is withheld from a stop
  that would take cover (`protectiveExitInventory.CoverRefusal`), except a
  shrink of a working stop; and both the hand-placed rule and the
  delta-reducing exit count every other working order on the underlying
  that takes cover away as filled, and none that adds cover
  (`workingCoverChanges`). Not judged: a stop already working, the stop
  guard's shrink, exit plans and the mandate's forced reduction. Protection
  armed on the full position through the owner queue is refused when it is
  prepared, judged on every share held (owner decision 2026-12-08 17:10
  CET); one already armed is left as it is.
- **A hand-placed order never uncovers a short option** (owner decision
  2026-12-06 15:12 CET, on an outside review's finding). The cap rule above
  let such an order out when it was under the cap. An order the owner places
  through `order.preview` that would leave more short options of a right
  uncovered than before is refused at preview and again at the send or the
  modify (`uncovered_short_option`, `internal/daemon/order_uncovered_short.go`),
  whatever its size, from quantities, right and expiry alone. The daemon's
  own previews (the mandate's forced reduction, protective stops, the owner
  queue, exit plans) are not judged by it; the proposal book holds strategy
  legs itself. A sale that opens a short option stays with
  `AllowOptionSellToOpen`.
- **Working orders.** The order and every other working order in its
  direction on the contract must stay within the held quantity, counted from
  the broker's open-order inventory plus Canary's own journal. An unavailable
  inventory, or a hand-placed combo whose legs are unknown, keeps the cap.
- **Unattended exits pass** ("Yes, pass", 2026-10-07 12:28 CEST): an option
  exit from a pre-authorised bucket passes the caps in one order when it
  meets every condition above. What remains is the price impact of one large
  exit, bounded by the line, both deltas, the cover rule, the limit price and
  the veto window.
- **Held-long exits** (owner decision 2026-10-12 19:55 CEST): a sell of at
  most the confirmed long position of its exact contract is admitted as a
  close or reduction, whatever else is working on the contract. Only an order
  that opens or flips a short needs `allow_stock_short` or
  `allow_option_sell_to_open`. A stale or incomplete position projection
  refuses the order. The caps still apply unless the exit also reduces delta.
  Accepted risk: a sale beside a hand order in TWS can together sell more
  than is held. Beside Canary's own stop it cannot
  ([protective-stop-guard.md](protective-stop-guard.md), "One-cancels-all").
- **Unchanged by this rule:** freeze, pins, previews and WhatIf, origin
  gating, owner approval, the drawdown brake, and the protective stop's own
  exemption.
- `policy check` judges with the same measure, minus the working-order
  inventory (`lot_above_trading_max`, `order_cap_splits_reduction`,
  `reduction_cap_above_order_cap`).

## Where related limits live

| Limit | File and key |
|---|---|
| Concentration, net exposure, margin headroom, premium budget | `rulebook-policy.toml` ([trading-rulebook.md](trading-rulebook.md)); rule 18 needs effective risk capital from this file |
| Mandate risk budget | `[mandate]` here ([mandate-risk-budget.md](mandate-risk-budget.md)); absent means inactive |
| Core sleeve | `[mandate.core]` here ([core-sleeve.md](core-sleeve.md)) |
| Reconciliation tolerances | `[recon]` here ([post-trade-truth.md](post-trade-truth.md)) |

## Not built

- MCP: the `policy` surface stays deferred from MCP as decided in phase 1.
  Its writes are human-only and the read view is CLI-first; only the
  read-only `canary_policy_check` is exposed (`internal/mcp/tools.go`).
- `canary policy preset`.
- Recorded as deferred in 2026-07 and not re-verified on 2026-12-06: push
  alerts for the constitution, automated reports (phase 4) and capital
  allocation responses (phase 5).

## Rollback

Never delete or replace `daemon.db`. Removing the brake or `[order_limits]`
changes the trading path. An older binary rejects a constitution that carries
`[order_limits]` and reads the gates from `config.toml` `[trading]` again:
before rolling back, restore the backup `policy ensure` wrote, or delete the
table and raise `policy_version`, and write the intended `[trading]` keys.
