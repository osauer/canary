# Risk Constitution (risk-policy.toml)

The risk constitution is the owner's file of capital numbers and per-order
limits, `~/.config/ibkr/policies/risk-policy.toml`. The name also covers the
daemon logic that judges orders and drawdown against that file. The guide for
the owner is
[docs/understand/risk-policy.md](../../docs/understand/risk-policy.md).

Four parts of the file can refuse an order:

- `[order_limits]` (`order_risk_limit`);
- the drawdown brake's block tier (`drawdown_brake`);
- the optional `[mandate]` (`mandate_budget`, `mandate_premium`;
  [mandate-risk-budget.md](mandate-risk-budget.md));
- the optional `[position_add]` stock admission
  ([position-add.md](position-add.md)).

The brake's warn tier and the `capital_drawdown` preview warning are advisory.

## Contract

Who owns what:

- The file is the only authority over personal capital numbers.
- Code owns the schema, the validation, the calculation, and the invariants no
  key can change.
- The daemon owns observed and derived state: the equity peak, the drawdown
  brake's latch, flows and overrides. It keeps them in `daemon.db`, in the
  `risk_capital` document, `capital_events` and `risk_policy_events`. The
  daily valuations its statements have left behind stand beside it in
  `risk_capital_valuations`; no order is judged on them. There is no file
  fallback for that state.

Missing and bad values:

- Capital amounts, drawdown thresholds, exception-duration caps and
  reconciliation tolerances are unapproved until the owner writes them.
- A missing required key reads `unapproved`. No code value stands in for it.
- Optional cadence keys have documented defaults.
- Unknown keys are rejected.
- A change needs a raised `policy_version`.
- If the file is bad, the last good policy stays in force. A missing file reads
  `absent`.
- `unapproved`, `unknown`, stale and unreconciled are separate states, and each
  is shown as such. Missing data never shows as ok.

What the gates can and cannot do:

- The gates here only refuse.
- No key or override can authorise an order. None can relax the freeze, the
  account, route or client pins, WhatIf (the broker's what-if preview of
  an order), preview tokens, journal integrity or agent-origin gating. The
  schema has no key for any of them.

Who can write:

- Policy writes (a capital event, an override, a drawdown reset, a peak
  correction) are accepted from a human origin only: a terminal or the
  paired device (`originIsHuman`). Agent sessions can only read.
- Desk's console can grant one override, `mandate.vol_target_pct`, on a device
  signature that Canary verifies (`internal/daemon/desk_override.go`). Every
  other override is granted from a human origin.

The policy's identity is the fingerprint `risk-constitution-fp-v1`
(`rpc.RiskPolicyResult.PolicyFingerprint`). Governance events carry it.

## Approved decisions

Other documents cite these by number.

1. **Capital anchor.** The anchor is a protected equity floor inside the
   account. Wealth outside the account cannot be observed and is not the
   anchor.
2. **Effective risk capital** = min(declared_risk_capital, equity −
   protected_floor). Buying power is never the risk budget.
3. **No auto-increase.** Deposits, profits and live events never raise
   declared risk capital. Only a fingerprinted policy revision does. The
   mandate departs from this on purpose
   ([mandate-risk-budget.md](mandate-risk-budget.md)).
4. **Drawdown ladder.** There are two tiers. Each is a percent of declared risk
   capital, consumed from the cash-flow-adjusted equity peak.
   - Warn is advisory and clears itself.
   - Block is a hard gate. When the block tier is latched or breached, it
     refuses every risk-adding order at preview, at admission and at the final
     wire guard, with the blocker `drawdown_brake`. Exempt are reductions,
     closes, cancels, hedge-classified entries, a staged roll of a held long
     option whose net price paid fits the notional cap in force
     ([order-staging.md](order-staging.md), "What bounds a roll"), and a
     staged buy-back of the
     same option contract that a staged sale sold the same day
     ([order-staging.md](order-staging.md), "What a buy-back is exempt
     from"). Both staged exemptions fail closed: when any input they need is
     unavailable, the order is refused. For a roll those are the two
     positions, the broker's positions report, the open orders, the staging
     record, the order limits and the exchange rate to base currency. The
     capital evidence itself is not one of them: a fitting roll passes when
     it is stale or missing, as it passes a latched brake.
   - `block_enforcement` accepts only `hard` or absent. `shadow` and
     `advisory` are refused.
   - While a `[mandate]` is active, the peak is the mandate's confirmed
     high-water mark, capped at the brake's own stored peak. A change in which
     peak is used is journaled as `brake_peak_source_changed`. Consumed is
     still a share of the hand-written `declared_risk_capital`.
5. **Resumption.** When the key is absent, `drawdown.release = "manual"` is
   the default. Under manual release, only a journaled human `reset-drawdown`
   clears a confirmed latch, so an upgrade never releases a brake.
   With `"automatic"`, the brake releases on a fresh equity reading from the
   same account that is strictly below the block threshold. The policy must
   be active, the base currency must match, and the equity and reconcile
   clocks must be current. Missing, stale, future or out-of-order evidence
   never releases it. A failed commit keeps the brake.
6. **Exceptions.** A one-shot override is human-only. It names one control,
   has a reason and has a hard expiry bounded by
   `override.max_duration_hours`. It is journaled with the fingerprint. A
   lasting change is a revision.
7. **Stale or unreconciled data.** The warn tier reads unknown and says so.
   The block tier refuses risk-adding orders when equity or reconcile evidence
   is stale, the ladder is unseeded or other capital evidence is missing. It
   does so because the brake cannot be shown to be released.
8. **Cadence.** Viewing the brief and clean monthly evidence are automated.
   They are never human attestations. Only exceptional repair goes back to the
   owner.
9. **Sibling pins.** The constitution records the id and version of each
   sibling policy it was approved against (the Rulebook, protection and
   stress policies). A change to a sibling policy is bookkeeping by default:
   it blocks nothing. Human surfaces show pins only when a live identity
   cannot be read. `inventory.require_signoff = true` restores the strict
   posture.

## Capital state

- Adjusted equity is equity minus cumulative flows. The peak tracks adjusted
  equity, so a deposit is not a peak and a withdrawal is not a drawdown.
- Flows confirmed by a broker statement are the authoritative flow input. A
  declared capital event bridges the gap until the statement arrives, and is
  provisional. Peak corrections key off statement value dates, once per line.
- Reconcile evidence comes in two forms. One is a human sign-off against a
  resolved `canary recon` report. The other is an automatic extension from a
  clean, fresh report within the `[recon]` tolerances, journaled with the
  origin `daemon-auto` ([post-trade-truth.md](post-trade-truth.md)).
- The block latch has two stages. It is provisional until statement coverage
  reaches the day it latched. It is then journaled once, as
  `drawdown_latch_dissolved` or `drawdown_latch_promoted`.

## Order limits

The per-order gates are risk limits. They live in `[order_limits]`, not in
`config.toml` `[trading]` and not in runtime settings. The code is
`internal/risk/order_limits.go`.

The keys are:

- `max_order_floor_base`, `max_order_pct_nlv`, `max_order_ceiling_base`;
- `max_option_contracts`;
- `allow_stock_short`, `allow_option_sell_to_open`;
- `max_bond_maturity_years`;
- the optional reduction pricing allowances, `reduce_allowance_pct` and
  `reduce_option_allowance_pct`;
- the staging caps `max_staged_waiting` and `max_staged_per_day`, which judge
  order staging only ([order-staging.md](order-staging.md)).

Cap in force = min(ceiling, max(floor, pct / 100 × NLV)).

How the cap is read and applied:

- The numbers are read from the file only. Compiled values exist to be written
  into the file by `canary policy ensure`. A key already written is
  never changed.
- A missing table or constitution refuses every order preview with
  `order_risk_limit`. So does a missing key, naming it, except the five
  below. This is the one control where absence fails closed.
- Five keys judge one kind of order, so their absence refuses only that
  kind (`MissingKeysForEveryOrder`). A missing `max_bond_maturity_years`
  refuses bond and bill buys. A missing reduction allowance refuses percent
  reductions. A missing staging cap refuses staging. None of them blocks an
  exit, a stop or any other order.
- NLV (net liquidation value) is the last current reading of the selected
  account in base currency, at most 15 minutes old. A reading that is older,
  missing, from another account or in another currency binds the floor: the
  cap in force is the floor.
- A `capital.base_currency` that differs from the account's refuses every
  order.
- The gate runs at preview, at admission and at the final wire guard
  (`validateOrderRiskAuthority`). Proposal readiness uses the same evaluation.

These are exempt from the cap in force:

- a protective stock stop within the long position
  ([protective-stop-guard.md](protective-stop-guard.md));
- a same-currency sweep bill within the sweep's own cap, when `[cash.sweep]
  bills_exempt_from_trading_max_notional = true`
  ([cash-sweep.md](cash-sweep.md));
- the index hedge future that passes its own rule
  ([index-hedge.md](index-hedge.md));
- a delta-reducing exit (below);
- a staged buy-back of the option contracts a staged sale sold the same day.
  The filled quantity of the sale it names, the broker's WhatIf and the
  person's Transmit bound it instead
  ([order-staging.md](order-staging.md), "What a buy-back is exempt from").

Two orders are exempt from `max_option_contracts`: a delta-reducing exit, and
that same buy-back.

The exception path is an override of the floor:

    canary policy override --control order_limits.max_order_floor_base --reason ... --hours N

It lifts the floor to the ceiling until it expires. It carries no value. No
other `[order_limits]` key accepts an override. `mandate.vol_target_pct` takes
one the same way, and no other `[mandate]` key does.

Bond maturity: `max_bond_maturity_years` is the longest time to maturity
allowed for a bond or bill buy, and Canary writes 30 years. Sells are never
judged by it. While the key is missing, only bond and bill buys are refused.

The retired `[trading]` keys still parse but are never read for a decision.
While one differs, `policy check` warns `retired_trading_gate`.

## Presets and Desk's order-cap saves

Three presets set the `[cash.sweep]` reserve pair and three keys here:
`max_order_floor_base`, `max_order_pct_nlv` and `max_option_contracts`.
Balanced is the compiled defaults. The values live in
`internal/daemon/policyedit/presets.go`. The ceiling, the permissions and the
bond maturity are in no preset. `Custom` is worked out from the values and
never stored.

- Desk is the one write path (`policy.cash.check`, `policy.cash.apply`). The
  files stay editable by hand. `canary policy preset` is not built.
- Any change to a cap key, up or down, needs a device confirmation. Canary
  verifies it itself, against the public key the owner pinned by hand under
  `[desk_device]`. An unsigned envelope, an unknown key or a broken chain is
  refused with `confirmation_unverifiable`, and nothing is written.
- The constitution is written first, then the protection file. A failure in
  between is reported as a partial save. Nothing is rolled back.
- Each revision is journaled as `order_limits_revision` in
  `risk_policy_events`.
- `canary policy ensure --apply-plan` refuses while a daemon holds the
  instance lock.
- Aggressive is the only preset that loosens. Under it, risk is still bounded
  by the ceiling, every other gate, the owner's approval of every order, and
  the device for every cap change.

## Delta-reducing exits

A tighter order cap must not block exits that reduce delta. The gate is
`internal/daemon/delta_reduction.go`; the measurement and the judgement it
shares with the policy check are `internal/daemon/bookdelta`.

- **The rule.** An order passes the notional cap and the option-contract cap
  when two things hold. It only closes or shrinks an existing position: it
  never opens, adds or flips. And it lowers the absolute net delta of both its
  underlying and the whole book. The deltas are the ones the daemon's risk
  verdicts use (`bookdelta.DollarDelta` × `bookdelta.BaseRate`).
- **Fail closed.** The cap stays in place on any of these: a stale row; a
  missing delta, spot or FX rate; a read that is not current or is for another
  account; any unmeasured line in the book. The refusal names the reason.
  Bills, bonds and conversions count as zero, and so does a stock row with
  zero value.
- **Protection is left out of the book**: the book's net delta excludes
  hedge-listed long puts. The exception is an order that sells one; it is
  judged against the whole book.
- **A held index future counts in the book** at its contract value. Any other
  non-equity row among the stocks is unmeasured and keeps the cap.
- **Uncovered short legs keep the cap**. After the order, short calls need
  long shares or long calls, and short puts need short shares or long puts. A
  long option covers a short one of the same right only if it expires on or
  after it. Closing a spread as one combo passes.
- **Stops and working orders respect the cover**. This has three parts, all
  using the cover count above (`bookdelta.Coverage`):
  - A stock trailing-stop proposal is sized on the shares that cover no short
    option. A line that is covered whole gets a blocked row
    (`shares_cover_short_options`, `bookdelta.SharesCoveringShortOptions`).
  - A stop that would take away cover does not get the protective-exit
    exemption from the notional cap (`protectiveExitInventory.CoverRefusal`).
    A shrink of a working stop is the exception.
  - Both the hand-placed rule and the delta-reducing exit count every other
    working order on the underlying that takes cover away as if it had filled.
    They count none that adds cover (`workingCoverChanges`).

  The cover rule does not judge a stop already working, the stop guard's
  shrink, exit plans or the mandate's forced reduction. Protection armed on
  the full position through the owner queue (owner orders in
  [queued-authorisations.md](queued-authorisations.md)) is refused when it is
  prepared, judged on every share held. Protection already armed is left as
  it is.
- **A hand-placed order never uncovers a short option**. The cap rule above
  judges size only, so it passes such an order when it is under the cap.
  This rule closes that gap: an order the owner places through `order.preview` is refused if it
  would leave more short options of a right uncovered than before. It is
  refused at preview and again at the send or the modify (`uncovered_short_option`,
  `internal/daemon/order_uncovered_short.go`). This applies whatever its size,
  and is judged from quantities, right and expiry alone. The daemon's own
  previews (the mandate's forced reduction, protective stops, the owner queue,
  exit plans) are not judged by it; the proposal book holds strategy legs
  itself. A sale that opens a short option is still governed by
  `AllowOptionSellToOpen`.
- **Working orders.** The order, plus every other working order in its
  direction on the contract, must stay within the held quantity. Canary counts
  them from the broker's open-order inventory plus its own journal. An
  unavailable inventory, or a hand-placed combo whose legs are unknown, keeps
  the cap.
- **Unattended exits pass**: an option exit from a pre-authorised bucket
  passes the caps in one order when it meets every condition above. What
  remains is the price impact of one large exit. That is bounded by the line,
  both deltas, the cover rule, the limit price and the veto window.
- **Held-long exits**: a sell of at most the confirmed long position of its
  exact contract is admitted as a close or reduction, whatever else is working
  on the contract. Only an order that opens or flips a short needs
  `allow_stock_short` or `allow_option_sell_to_open`. A stale or incomplete
  position projection refuses the order. The caps still apply unless the exit
  also reduces delta. Accepted risk: a sale beside a hand order in TWS can,
  together with it, sell more than is held. Beside Canary's own stop it
  cannot ([protective-stop-guard.md](protective-stop-guard.md),
  "One-cancels-all").
- **Unchanged by this rule:** the freeze, pins, previews and WhatIf, origin
  gating, owner approval, the drawdown brake, and the protective stop's own
  exemption.
- `policy check` judges with the same measure, but without the working-order
  inventory (`lot_above_trading_max`, `order_cap_splits_reduction`,
  `reduction_cap_above_order_cap`).

## Where related limits live

| Limit | File and key |
|---|---|
| Concentration, net exposure, margin headroom, premium budget | `rulebook-policy.toml` ([trading-rulebook.md](trading-rulebook.md)); rule 18 needs effective risk capital from this file |
| Mandate risk budget | `[mandate]` here ([mandate-risk-budget.md](mandate-risk-budget.md)); inactive when absent |
| Core sleeve | `[mandate.core]` here ([core-sleeve.md](core-sleeve.md)) |
| Reconciliation tolerances | `[recon]` here ([post-trade-truth.md](post-trade-truth.md)) |

## Not built

- MCP: the `policy` surface stays deferred from MCP, by decision. Its
  writes are human-only and its read view is CLI-first. Only the read-only
  `canary_policy_check` is exposed (`internal/mcp/tools.go`).
- `canary policy preset`.
- Push alerts for the constitution, automated reports (phase 4) and capital
  allocation responses (phase 5) are deferred.

## Rollback

Never delete or replace `daemon.db`.

Removing the brake or `[order_limits]` changes the trading path. An older
binary rejects a constitution that carries `[order_limits]`, and reads the
gates from `config.toml` `[trading]` again. Before rolling back, restore the
backup `policy ensure` wrote, or delete the table and raise `policy_version`,
and write the intended `[trading]` keys.
