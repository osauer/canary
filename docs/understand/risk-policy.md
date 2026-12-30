# Writing a risk policy

Updated: 2026-12-06 11:15 CET

The personal risk policy is one TOML file you write. It holds your capital
numbers, the drawdown ladder, the per-order limits and, if you want one, the
mandate. [Trading policy](policy.md) says who owns each control;
this page says what each key does.

## Where the file lives

```text
~/.config/ibkr/policies/risk-policy.toml
```

The path is fixed, so the file that governs risk cannot be moved by a config
key. When it is missing, the installer and each daemon start write a
skeleton; `canary policy default constitution` prints it (`constitution` is
the risk policy's name in commands). In the skeleton:

- Every capital key is a commented placeholder with no recommendation. While
  any required one is missing, the whole capital tier reads `unapproved`.
- `[order_limits]` carries Canary's starting limits, which apply until you
  change them ([Order limits](policy.md#order-limits)).
- The `[mandate]` tables are commented proposals.

The envelope is fixed. `policy_version` is a positive integer you raise with
every edit.

```toml
kind = "canary.risk_policy"
schema_version = 2
policy_id = "risk-constitution"
policy_version = 1
```

Unknown keys fail the load. The schema bounds the shape of a number, never
its level: percentages lie in `(0, 100]`, `warn_consumed_pct` is below
`block_consumed_pct`, `declared_risk_capital` is positive, `protected_floor`
is not negative.

## What each section governs

| Section | Keys | What they govern |
|---|---|---|
| `[capital]` | `base_currency`, `protected_floor`, `declared_risk_capital`, `max_equity_age_minutes`, `max_unreconciled_days` | The currency of every figure, equity that is never risk capital, the money you allow at risk, and how old an equity reading or a reconciliation may be. A `base_currency` that differs from the account's makes equity unusable and refuses every order; nothing is converted. |
| `[drawdown]` | `warn_consumed_pct`, `block_consumed_pct`, `block_enforcement`, `release` | The two tiers of the ladder and how a latched brake clears ([The drawdown brake](#the-drawdown-brake)). |
| `[override]` | `max_duration_hours` | The longest a one-shot exception may run. Until you write it, overrides are unavailable. |
| `[recon]` | `amount_tolerance_pct`, `amount_tolerance_min`, `date_window_business_days`, `max_report_age_days`, `max_equity_divergence_pct` | Which differences between the broker statement and your declared capital events are raised, and how old the statement may be. |
| `[cadence]` | `morning.class`, `eod.class`, `weekly.class`; optional `[cadence.nudges]`, `[cadence.monthly]` | Which routine reviews are journaled and when reminders fall. Advisory only; every value has a default. |
| `[inventory]` | `rulebook`, `protection`, `stress`, `require_signoff` | The versions of the other policy files this one was written against. With `require_signoff = true` a changed file blocks the monthly review until you update its pin; off by default. |
| `[order_limits]` | see [Order limits](policy.md#order-limits) | The per-order caps every preview and send must pass. |
| `[position_add]` (optional) | `admission_contract`, `max_stock_pct_nlv`, `max_underlying_stock_pct_nlv` | Ceilings for buying stock ([Opening or adding stock](#opening-or-adding-stock)). No defaults. |
| `[portfolio_plan]` (optional) | `contract`, `valid_until`, `targets` | An advisory choice of one next portfolio action from target bands you write. It reserves no cash and grants no authority. |
| `[desk_device]` (optional) | `companion`, `passkey` | Public keys of the devices Canary Desk enrolled. Canary checks a Desk save's device confirmation against them before that save changes `[order_limits]`. |

### The mandate tables

All are optional. Without `[mandate]` none of this runs.
[Concepts](concepts.md#mandate) explains the verdict.

| Table | Keys | What they govern |
|---|---|---|
| `[mandate]` | `max_loss_pct`, `vol_target_pct`, `tax_reserve_base`, `started_at`, `gap_shock_pct`, `gap_room_pct`, optional `index_gap_shock_pct` | The largest loss as a share of the budget base, the risk budget at full room, and the one-name gap stress. A broad index fund takes `index_gap_shock_pct` when written. |
| `[mandate.sleeves]` | `owner_vol_pct`, `core_vol_pct`, `overlay_vol_pct`, optional `owner_stop_pct` | The sleeves' risk allocations. A machine sleeve reserves its allocation only while its rule sends orders; your own sleeve receives the rest, and `owner_vol_pct` is recorded only. |
| `[mandate.iv_fallback]` | `short_band_pct`, `month_band_pct`, `long_band_pct`, `measured_pct`, `range_pct` | What an option without its own implied volatility does to the verdict. Canary prices it at the volatility its mark implies, moves that down and up by the band for its time to expiry (under 8 days, 8 to 35, beyond), and reads the verdict at both edges. Without the table, one such option leaves the verdict `unknown`. |
| `[mandate.index_hedge]` | `max_contracts` | Permission to place the index hedge, and the most contracts one hedge may hold. Without it the plan prices the hedge and placing is refused. |
| `[mandate.regime_gate]` | `breadth_min_pct`, `half_scale_pct`, `stale_after_sessions`, `confirm_closes` | The regime gate's thresholds. Without the table the gate reads off. |
| `[mandate.reduction]` | `cheap_leg_give_pct_of_loss`, `unfilled_step_after_minutes`, `unfilled_steps` | How the forced reduction prices a cut with a wide spread, and how an unfilled cut that Canary placed moves toward the bid ([Forced reduction](../operate/protection.md#forced-reduction)). |
| `[mandate.core]` | `rule`, `isin`, `currency`, `scale_pct`, `band_pct`, `min_order_base`, `max_value_pct`; optional `con_id`, `exchange`, `stage`, `spec_hash`, `kill_drawdown_k` | The core sleeve: one broad index fund held while its month-end close is above its 10-month average. In `shadow`, or with no `stage`, it proposes nothing. Written `live` with `spec_hash` (the full value is `spec_hash` in `canary core --json`; the screen shows its first 12 characters), each monthly decision becomes at most one proposal row that you confirm on your device; it is never pre-authorised. `canary core` shows the decision and names any missing key. |
| `[mandate.strategies.<id>]` | `rule`, `spec_hash`, `sleeve`, `risk_allocation_pct`, `stage`, `scale_pct`, and the rule's own keys | One rule-based strategy beside the core, at stage `shadow`, `live` or `suspended`. `canary strategy ID` shows its decision and names any missing key. |

Once you write `[mandate]`, the next daemon start writes
`[mandate.iv_fallback]`, `[mandate.index_hedge]` (`max_contracts = 25`),
`[mandate.regime_gate]` and `[mandate.reduction]` at Canary's defaults, once,
after a backup and with a higher `policy_version`. A table you delete
afterwards is not written again; delete `[mandate.index_hedge]` to keep the
hedge unplaceable.

`owner_stop_pct` gives your own sleeve a drawdown stop inside the book's
maximum loss. When the sleeve's drawdown reaches it, the forced reduction
cuts the sleeve to half its risk, once, and the sleeve adds nothing, stock or
option, until the drawdown is back under the release level: five points under
the stop, or half the stop when the stop is below ten.

## The drawdown brake

The warn tier adds an advisory `capital_drawdown` cause to a preview. The
block tier is the brake:

- `block_enforcement` accepts only `hard`, also when omitted.
- While the block tier is reached or the brake is latched, orders that add
  risk are refused with `drawdown_brake`. Reductions, closes, cancels and
  qualifying hedges stay available. So do two staged orders: buying back the
  same option contracts you sold that day, and rolling an option you hold into
  a later expiry at a net price that fits the order cap
  ([Staged orders](../operate/orders.md#staged-orders)).
- **Old or missing capital evidence also refuses additions**, because the
  brake cannot be shown released.
- The brake latches provisionally. The broker statement for that day releases
  it when a confirmed withdrawal explains the drop, and confirms it otherwise.
- A confirmed latch clears by `release`: `manual` (the default) until you run
  `canary policy reset-drawdown --reason "..."`, which measures drawdown from
  a new peak; `automatic` also when verified drawdown is back below the block
  level, keeping the peak.

The ladder measures one account against its own cash-flow-adjusted peak.
Paper and live are kept apart. With a `[mandate]`, the peak is the mandate's
high-water mark, so the brake and the maximum loss measure the same fall.

## Making a revision effective

1. Edit the file and raise `policy_version`. Changed content at the same or a
   lower version reads `drift`, and the last accepted version stays in force.
2. Wait up to 30 seconds for the reload.
3. Run `canary policy show`. `error` means bad syntax, an unknown key or a
   failed validation; `absent` means the file is missing. In both cases the
   last good policy stays active. Deleting the file does not retire it.
4. Read the "Waiting on your decisions" list.

`canary policy show --explain` prints every key with its value, source and
enforcement class.

## Bounded exceptions

```sh
canary policy override --control <key> --reason "..." --hours <n>
```

`--hours` is at most `override.max_duration_hours`. Each grant is journaled
with its reason and expires on its own. Three overrides change behaviour:

- `capital.max_unreconciled_days` extends that deadline.
- `order_limits.max_order_floor_base` lifts the order cap to the ceiling.
- `mandate.vol_target_pct` lifts the mandate's additions gate and the option
  premium limits for your own orders. The drawdown brake, the maximum loss,
  your sleeve's stop, the order caps and each order's confirmation still
  apply.

Overrides on other keys are recorded and change nothing. The account and
route pins, the freeze, preview tokens, the broker's WhatIf and origin gating
have no keys and cannot be overridden.

The governance commands (`capital-event`, `override`, `reset-drawdown`,
`correct-peak`) are refused from an agent session. The daemon accepts these
writes from a human origin only: you at a terminal, or you on a paired
device. An agent can read the policy and run the read-only
`canary_policy_check`.

## Opening or adding stock

```sh
canary add plan SYMBOL --currency CCY --limit PRICE --max
canary add plan SYMBOL --currency CCY --limit PRICE --quantity N
canary add preview ...
```

`--max` asks for the largest whole-share addition that passes every check;
`--quantity` checks an exact one. The plan shows allocation room, cash after
fees, the risk checks and stop coverage. `add preview` prepares the order;
sending it needs your separate confirmation. MCP `canary_add` plans only.

- `[position_add]` caps all stock (`max_stock_pct_nlv`) and stock in one
  underlying (`max_underlying_stock_pct_nlv`), pending buys included.
- `admission_contract = "stock-entry-v1"` is a separate decision: it applies
  the same checks to every ordinary stock buy that increases a long position
  ([The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)).
- The purchase must fit settled cash in its own currency after fees and the
  cash reserve, and the broker's margin simulation must keep the headroom
  floor.
- Missing evidence holds the order. So can unknown pending activity or
  pending non-stock orders.
- Existing stops keep their quantity. The plan shows share coverage before
  and after.
