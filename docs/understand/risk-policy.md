# Writing a risk policy

Updated: 2026-12-06 11:15 CET

`~/.config/ibkr/policies/risk-policy.toml` (`constitution` in CLI subcommands)
holds your capital bounds, drawdown ladder, `[order_limits]` and optional
`[mandate]`. [Trading policy](policy.md) defines control ownership; this guide
documents every section and key.

## Where the file lives

The path `~/.config/ibkr/policies/risk-policy.toml` is fixed and cannot be
redirected by `config.toml`. On first start, Canary writes a skeleton
(`canary policy default constitution` prints it) containing commented capital
placeholders (`unapproved` until filled), baseline `[order_limits]`
([Order limits](policy.md#order-limits)), and commented `[mandate]` templates.
Every revision increments `policy_version` inside this fixed envelope:

```toml
kind = "canary.risk_policy"
schema_version = 2
policy_id = "risk-constitution"
policy_version = 1
```

Unknown keys fail validation. Schema checks validate shapes rather than risk
appetite: percentages in `(0, 100]`, `warn_consumed_pct < block_consumed_pct`,
`declared_risk_capital > 0`, and `protected_floor >= 0`.

## What each section governs

| Section | Keys | Purpose |
|---|---|---|
| `[capital]` | `base_currency`, `protected_floor`, `declared_risk_capital`, `max_equity_age_minutes`, `max_unreconciled_days` | Account currency (mismatch blocks all orders without conversion), non-risk equity floor, risk capital, and freshness bounds for equity and reconciliation. |
| `[drawdown]` | `warn_consumed_pct`, `block_consumed_pct`, `block_enforcement`, `release` | Advisory warn tier and hard drawdown brake ([The drawdown brake](#the-drawdown-brake)). |
| `[override]` | `max_duration_hours` | Maximum lifetime of a timed override (overrides disabled until set). |
| `[recon]` | `amount_tolerance_pct`, `amount_tolerance_min`, `date_window_business_days`, `max_report_age_days`, `max_equity_divergence_pct` | Interactive Brokers (IBKR) Flex reconciliation tolerances and maximum statement age. |
| `[cadence]` | `morning.class`, `eod.class`, `weekly.class`; optional `[cadence.nudges]`, `[cadence.monthly]` | Advisory review journalling and reminder schedules (all defaulted). |
| `[inventory]` | `rulebook`, `protection`, `stress`, `require_signoff` | Companion policy version pins (`require_signoff = true` holds monthly sign-off on drift; default `false`). |
| `[order_limits]` | See [Order limits](policy.md#order-limits) | Per-order notional, contract, shorting, bond-maturity and Trader Workstation (TWS) staging caps. |
| `[position_add]` (optional) | `admission_contract`, `max_stock_pct_nlv`, `max_underlying_stock_pct_nlv` | Net liquidation value (NLV) ceilings on stock purchases ([Opening or adding stock](#opening-or-adding-stock); no defaults). |
| `[portfolio_plan]` (optional) | `contract`, `valid_until`, `targets` | Advisory next-action selector from target bands (reserves no cash, grants no authority). |
| `[desk_device]` (optional) | `companion`, `passkey` | Enrolled Canary Desk device public keys required to verify Desk edits to `[order_limits]`. |

### Optional mandate tables

Omit `[mandate]` to disable whole-book mandate gating
([Concepts](concepts.md#mandate)). Once you write `[mandate]`, the next daemon
start backs up the file, seeds `[mandate.iv_fallback]`, `[mandate.index_hedge]`
(`max_contracts = 25`; delete the table afterwards to keep hedges unplaceable;
deleted tables are not re-added), `[mandate.regime_gate]` and
`[mandate.reduction]`, and increments `policy_version`:

| Table | Keys | Purpose |
|---|---|---|
| `[mandate]` | `max_loss_pct`, `vol_target_pct`, `tax_reserve_base`, `started_at`, `gap_shock_pct`, `gap_room_pct`, optional `index_gap_shock_pct` | Maximum loss and target volatility as shares of budget base, plus single-name (and broad-index) gap stress. |
| `[mandate.sleeves]` | `owner_vol_pct`, `core_vol_pct`, `overlay_vol_pct`, optional `owner_stop_pct` | Sleeve risk shares (machine sleeves reserve share only while active; `owner` gets the remainder). When `owner` drawdown hits `owner_stop_pct`, forced reduction halves `owner` risk once and blocks new `owner` stock/option buys until drawdown recovers 5 percentage points below the stop (or half the stop when `< 10`). |
| `[mandate.iv_fallback]` | `short_band_pct`, `month_band_pct`, `long_band_pct`, `measured_pct`, `range_pct` | Implied-volatility stress bands (`< 8d`, `8-35d`, `> 35d`) around mark-implied IV when an option lacks broker IV (without this table, missing IV yields `unknown`). |
| `[mandate.index_hedge]` | `max_contracts` | Enables placing Micro E-mini S&P 500 hedges up to `max_contracts`. |
| `[mandate.regime_gate]` | `breadth_min_pct`, `half_scale_pct`, `stale_after_sessions`, `confirm_closes` | Thresholds for the read-only [`canary strategy-one`](../reference/cli.md#canary-strategy-one) regime gate. |
| `[mandate.reduction]` | `cheap_leg_give_pct_of_loss`, `unfilled_step_after_minutes`, `unfilled_steps` | Wide-spread pricing and bid-stepping rules for daemon-placed cuts ([Forced reduction](../operate/protection.md#forced-reduction)). |
| `[mandate.core]` | `rule`, `isin`, `currency`, `scale_pct`, `band_pct`, `min_order_base`, `max_value_pct`; optional `con_id`, `exchange`, `stage`, `spec_hash`, `kill_drawdown_k` | Monthly 10-month-SMA broad-index core sleeve (`shadow` proposes nothing; `live` with full `spec_hash` from `canary core --json` drafts at most one manual-confirmation proposal per month, never pre-authorised). |
| `[mandate.strategies.<id>]` | `rule`, `spec_hash`, `sleeve`, `risk_allocation_pct`, `stage`, `scale_pct`, plus rule keys | Rule-based strategy (`shadow`, `live`, `suspended`), inspected via `canary strategy ID`. |

## The drawdown brake

Drawdown measures cash-flow-adjusted fall from peak separately for paper and
live accounts (sharing the mandate high-water mark when `[mandate]` is active).
`warn_consumed_pct` attaches an advisory `capital_drawdown` preview notice;
`block_consumed_pct` (`block_enforcement = "hard"`, the only permitted value)
is the brake:

- When reached or latched (or when capital/reconciliation evidence is stale or
  missing), risk-adding orders are refused with `drawdown_brake`.
- Reductions, closes, cancels, qualifying hedges, same-day staged option
  buy-backs (`--replaces`), and staged debit rolls of held long options into a
  later expiry within the order cap remain permitted
  ([Staged orders](../operate/orders.md#staged-orders)).
- Latches open provisionally: once that day's Flex statement arrives, a
  confirmed withdrawal explaining the drop releases the latch automatically;
  otherwise it confirms and clears according to `release` (`"manual"` default
  via `canary policy reset-drawdown --reason "..."` resetting a new peak, or
  `"automatic"` once verified drawdown recovers below `block_consumed_pct`
  against the existing peak).

## Making a revision effective

Edit `risk-policy.toml`, increment `policy_version`, wait up to 30 seconds, and
run `canary policy show [--explain]` to confirm zero `drift`/`error` and review
any `Waiting on your decisions` items.

## Bounded exceptions

Issue a journalled, auto-expiring override (up to `override.max_duration_hours`)
from a human terminal or paired device:

```sh
canary policy override --control <key> --reason "..." --hours <n>
```

Three controls alter runtime gates:
- `capital.max_unreconciled_days`: extends the reconciliation deadline.
- `order_limits.max_order_floor_base`: raises the active order cap to
  `max_order_ceiling_base`.
- `mandate.vol_target_pct`: lifts the mandate additions gate and option premium
  caps for owner orders (drawdown brake, maximum loss, `owner_stop_pct`, order
  caps and per-order confirmation remain binding).

Account/route pins, `trading.freeze`, preview tokens, WhatIf and origin gates
cannot be overridden. Governance writes (`capital-event`, `override`,
`reset-drawdown`, `correct-peak`) reject agent origins; Model Context Protocol
(MCP) agents can read policy state via `canary_policy_check`.

## Opening or adding stock

Size or preview stock additions against allocation, settled currency cash (after
fees and reserve), IBKR WhatIf margin headroom and existing stop coverage
(`canary_add` over MCP plans only; `add preview` prepares an order requiring
separate confirmation):

```sh
canary add plan SYMBOL --currency CCY --limit PRICE [--max | --quantity N]
canary add preview ...
```

`[position_add]` enforces `max_stock_pct_nlv` and
`max_underlying_stock_pct_nlv` (including working buys), holding on missing
evidence or unresolved non-stock orders. Setting
`admission_contract = "stock-entry-v1"` extends those checks plus rulebook
stock-entry gates to every ordinary long-increasing stock buy
([The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)).
