# Trading policy

Updated: 2026-12-30 10:55 CET

You set how much capital may sit at risk; Canary stores those limits in local
TOML files, evaluates them against current Interactive Brokers (IBKR) and
statement evidence, and refuses orders that breach enforceable caps. Every
order still requires submit authority (your confirmation per trade, or a
pre-authorised bucket / queued order confirmed on a paired device via Canary
Desk, a private project; open-source installs confirm per order;
[Protection](../operate/protection.md), [Cash management](../operate/cash.md)),
apart from Canary's three automatic protective-stop maintenance actions that
never buy or oversell ([Gated orders](../operate/orders.md)).

> A policy result, proposal or preview is never permission to submit an order.

Missing or stale inputs evaluate to `unknown`, never `pass`. Local logs record
what Canary saw and decided; only broker confirmations and Flex statements
establish market execution. Canary serves one trader and one account, with no
multi-user roles or dual sign-off.

## Where controls live and who changes them

[![Who controls policy, settings, analytical models, and the broker safety path](../../site/diagrams/policy-authority.svg)](../../site/diagrams/policy-authority.svg)

| Control | Location | Scope | How it changes |
|---|---|---|---|
| Personal risk policy | `~/.config/ibkr/policies/risk-policy.toml` | Capital, reconciliation bounds, drawdown brake, `[order_limits]`, mandate and stock-add gates (can refuse orders). | Edit values and bump `policy_version`; `canary policy override` for bounded exceptions ([Writing a risk policy](risk-policy.md)). |
| Rulebook policy | `rulebook-policy.toml` | Thresholds and modes behind `canary rules` (advisory, with two hard-gate paths: [The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)). | `canary rules policy set KEY=VALUE`, or edit and bump `policy_version`. |
| Protection and opportunity policies | `protection-policy.toml`, `opportunity-policy.toml` | Defensive proposals, cash management, option-exercise candidates and `canary add` option-picker bands. | Edit and bump `policy_version` (`[add]` picker bands apply on reload without a bump). |
| Runtime settings | `daemon.db` | Feature toggles (no order limits). | `canary settings set` (`trading.freeze` requires an interactive terminal). |
| Analytical models & broker safety controls | Compiled binary | Rulebook/Regime/Stress math; account/mode pins, freeze, preview tokens, WhatIf, journal health and origin checks (no policy or setting can weaken them). | Binary release. |

The Model Context Protocol (MCP) server exposes no order-transmission or
policy-mutation tool (only untransmitted Trader Workstation (TWS) draft
staging: [Staged orders](../operate/orders.md#staged-orders)); CLI agents act
only on your current-turn instruction.

## How policy versions behave

While a daemon runs:
1. Valid initial loads or valid edits with a higher `policy_version` take effect
   (within 30 seconds).
2. Modified content at the same or lower `policy_version` flags `drift` and
   keeps the prior accepted policy active (`policy_version` tracks content
   fingerprints invariant to comments, whitespace and retired keys, preserving
   active notice windows and prepared actions across non-semantic edits).
3. Syntax errors, unknown keys or failed validation report `error` and keep the
   prior policy active (protection/opportunity files that failed at startup are
   accepted at any version once fixed).
4. Deleting `risk-policy.toml` reports `absent` rather than retiring limits.

Drifted or unreadable files never block manual reads, trims or exits, but pause
pre-authorised submissions (`automation_paused` on broken protection files) and
block option-exercise previews/submits (on broken opportunity files). Because
accepted versions live in daemon memory, an edit saved at the same
`policy_version` while the daemon is stopped loads on next start; always bump
`policy_version` on material edits.

## Policy files Canary writes for you

Installation and every daemon startup run `canary policy ensure`:

- Missing files under `~/.config/ibkr/policies/` are created (`0600`) with
  `# Canary defaults, not yet reviewed.` (status `default, unreviewed` until
  you remove that header). Capital figures, budget-reduction caps,
  `pre_authorised` lists, automatic drawdown release and `[cash.sweep]` ship as
  commented placeholders whose features wait on your numbers.
- Existing files migrate in place on upgrade after saving
  `<file>.bak-<release>-<time>` (retaining the 5 newest plus any under 30
  days): new keys gain commented defaults, retired keys are commented out, your
  values stay untouched, and `policy_version` increments only when missing
  `[order_limits]`, cash sizing keys or `[mandate]` sub-tables are added.
  Malformed files are left untouched.

```sh
canary policy ensure --dry-run
canary policy show [--explain | SECTION | --json]
canary policy default NAME
```

`SECTION` accepts `constitution` (`risk-policy.toml`), `rulebook`,
`protection`, `opportunity`, `trading`, `runtime`, or a table name such as
`order_limits`. `--explain` and `--json` (`effective`) label each value's
source: `file`, `default`, `machine`, `needs your number`, `not written`,
`unapproved`, `retired`, `in force`, `config`, `runtime` or `build`.

## Configure the available controls

### Personal risk policy

Authoring rules live in [Writing a risk policy](risk-policy.md). Capital,
drawdown and reconciliation keys carry no defaults, and mutating `canary policy`
subcommands reject agent sessions (human terminal or paired device only).

### Order limits

Per-order caps are read solely from `[order_limits]` in `risk-policy.toml`
(legacy `config.toml` `[trading]` and `trading.limits.*` keys are retired):

| Key | Meaning | Seeded default |
|---|---|---|
| `max_order_floor_base` | Minimum notional cap in base currency | Legacy `[trading].max_notional`, else `10,000` |
| `max_order_pct_nlv` | Percent of net liquidation value (NLV) scaling the cap between floor and ceiling | `10.0` |
| `max_order_ceiling_base` | Maximum notional cap in base currency (set equal to floor for a fixed cap) | `100,000` |
| `max_option_contracts` | Maximum contracts per option order (or per leg of a strategy/roll) | Legacy `[trading].max_option_contracts`, else `10` |
| `allow_stock_short` | Permit stock/ETF orders that open or flip short | Legacy `[trading].allow_stock_short`, else `false` |
| `allow_option_sell_to_open` | Permit option orders that sell to open | Legacy `[trading].allow_option_sell_to_open`, else `false` |
| `max_bond_maturity_years` | Maximum whole years to maturity on bond/bill buys (no override; unreadable maturity refused; sales exempt) | `30` |
| `reduce_allowance_pct` | Maximum stock percentage-reduction limit offset through bid/ask | `1.0` |
| `reduce_option_allowance_pct` | Maximum option percentage-reduction limit offset through bid/ask (min 1 tick) | `5.0` |
| `max_staged_waiting` | Maximum untransmitted staged orders waiting in TWS over 24h | `5` |
| `max_staged_per_day` | Maximum orders staged in TWS within 24h | `20` |

```text
cap in force = min(max_order_ceiling_base, max(max_order_floor_base, max_order_pct_nlv / 100 * NLV))
```

NLV uses the latest account snapshot (<= 15 minutes old; if unreadable, the
floor applies and is flagged; e.g. with `10,000` / `10%` / `100,000`, NLV
`240,000` yields `24,000`, `80,000` hits the `10,000` floor, and `2,500,000`
hits the `100,000` ceiling). Missing core keys refuse every preview with
`order_risk_limit` (missing bond, reduce-allowance or staging keys hold only
their own paths). Only `order_limits.max_order_floor_base` accepts a timed
`canary policy override` (lifting the cap to `max_order_ceiling_base`).

Exemptions from the notional cap:
- Protective stock sell stops covering at most held long shares with no
  competing working sells.
- Same-currency cash-sweep bill orders within the sweep's cap when
  `bills_exempt_from_trading_max_notional = true`.
- Index-hedge futures orders passing `[mandate.index_hedge]` rules
  ([Index hedge](../operate/protection.md#index-hedge); other futures refused).
- Delta-reducing closes/trims that shrink a held position without flipping it
  and lower absolute net delta on both the underlying and the book (measured excluding
  index-put protection unless selling that put; also exempt from
  `max_option_contracts`). Exits keep the cap if closing an equity-hedging put
  or short call raises underlying delta, if any book line has stale/missing
  quote/delta/spot/FX, if the exit uncovers a short option, or if combined
  working orders could oversell held quantity (unreadable open orders keep the
  cap).
- Same-day staged buy-backs (`--replaces`) of exact filled staged option sales
  pass both `max_option_contracts` and the notional cap
  ([Staged orders](../operate/orders.md#staged-orders)). Staged held
  long-option rolls pass neither: their net debit is checked against the
  notional cap and each leg against `max_option_contracts`.

`allow_stock_short` and `allow_option_sell_to_open` apply only to orders that
open or flip short; sales up to broker-confirmed held quantity count as closes
(stale or incomplete position reads refuse the order).

### Protection, opportunity and runtime settings

Edit `protection-policy.toml` and `opportunity-policy.toml` with bumped
`policy_version` ([configuration reference](../reference/config.md)). Inspect
or update runtime toggles via `canary settings show` and
`canary settings set <key>=<value|null>`.

## Check a policy for plausibility

`canary policy check [--offline] [--config PATH] [--json]` (also exposed via
`policy.snapshot` RPC and `canary_policy_check`) cross-validates `config.toml`
and all four policy files against each other and the live book, exiting `1` on
`error` findings (`--offline` runs file-only rules):

| Rule | Severity | Book | Finding |
|---|---|---|---|
| `file_refused` | error | no | Policy file failed parsing/validation; prior policy or defaults remain active. |
| `order_limits_missing` | error | no | Missing `risk-policy.toml` or `[order_limits]` key blocks all order previews. |
| `cap_above_trading_max` | error | no | Cash-sweep cap exceeds `[order_limits]` cap without `bills_exempt_from_trading_max_notional = true`. |
| `sweep_minimum_above_cap` | error | no | Sweep currency minimum buy exceeds sweep cap or non-exempt order cap. |
| `watch_act_inverted` | error | no | Watch threshold exceeds act, hedge min exceeds max, or drawdown warn exceeds block. |
| `regime_loosens_under_stress` | error | no | Stress regime budget is looser or hedge band lower than a calmer regime set. |
| `order_entry_off_for_active_bucket` | error | no | Active or pre-authorised bucket configured while `[trading].mode` disables writes. |
| `settlement_route_expired` | error | no | Sweep currency `settlement_valid_through` date has passed. |
| `base_currency_mismatch` | error | yes | `risk-policy.toml` `base_currency` disagrees with the broker account. |
| `mandate_keys_inconsistent` | error | no | `vol_target_pct > max_loss_pct`, sleeve share exceeds target, or future `started_at`. |
| `lot_above_trading_max` | error | yes | Single contract of a held option exceeds the order cap and would not qualify as delta-reducing. |
| `cap_without_fx_headroom` | warn | no | Foreign-currency cap sits within 2% of base order cap. |
| `sweep_nothing_to_buy` | warn | no | Enabled sweep currency lists no eligible bills. |
| `order_cap_vs_nlv` | warn | yes | Per-order cap is < 2% or > 50% of NLV. |
| `order_cap_splits_reduction` | warn | yes | Order cap splits a planned trim or bound option exit into > 5 orders. |
| `cash_reserve_vs_nlv` | warn | yes | Sweep cash reserve is < 2% or > 50% of NLV. |
| `protected_floor_vs_equity` | warn | yes | Protected floor >= equity or leaves less headroom than declared risk capital. |
| `declared_risk_vs_nlv` | warn | yes | Declared risk capital is > NLV or < 2% of NLV. |
| `mandate_realised_drawdown` | warn | daemon | Risk base is >= 0.5 * `max_loss_pct` below high-water mark, or capital state unmeasured. |
| `mandate_realised_volatility` | warn | daemon | 20- or 60-day realised risk-base volatility exceeds 1.25 * `vol_target_pct`. |
| `sweep_buys_while_borrowed` | warn | yes | `no_buy_while_borrowed = false` while a currency carries a negative cash balance. |
| `leveling_debit_inside_band` | warn | yes | Negative currency balance sits inside levelling `trigger_base`. |
| `sweep_minimum_uneconomic` | warn | yes | Minimum bill buy earns less over Flex broker cash rate than estimated commission. |
| `retired_trading_gate` | warn | no | Retired `config.toml` `[trading]` limit differs from `[order_limits]`. |
| `retired_cash_interest_key` | warn | no | Sweep table still carries retired `cash_interest_*` keys. |
| `version_not_bumped` | warn | daemon | File content changed without incrementing `policy_version`. |
| `dated_assumption_expired` | warn | no | Directional intent `expires_at` date has passed. |
| `dated_assumption_expiring` | info | no | Directional intent `expires_at` ends within 14 days. |
| `file_unreviewed` | info | no | Policy file still carries the unreviewed default header. |
| `index_hedge_unplaceable` | info | no | `[mandate]` configured without `[mandate.index_hedge] max_contracts`. |
| `compiled_default_in_force` | info | no | Missing sweep sizing key leaves sweep at `needs_your_number`. |
| `sweep_cap_exempt` | info | no | Reports whether `bills_exempt_from_trading_max_notional` is active and exercised. |
| `reduction_cap_above_order_cap` | info | no | `risk_reduction` or `budget_reduction` cap exceeds order cap, relying on delta-reduction exemption. |

Heuristic bounds (`2%`/`50%` NLV, `5` orders, `2%` FX headroom, `14` days, and
assumed bill yield/commission vs Flex cash rates) are advisory diagnostics, not
runtime blocks.

## Change a policy safely

Record `canary policy show` (version and fingerprint), edit only decided keys,
increment `policy_version` monotonically, wait up to 30 seconds for reload, and
verify with `canary policy show` and `canary policy check`.
