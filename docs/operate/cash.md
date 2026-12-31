# Cash management

Updated: 2026-12-06 11:15 CET

Canary's cash management covers two off-by-default mechanisms configured under
`[cash]` in `~/.config/ibkr/policies/protection-policy.toml` (bump
`policy_version` on every edit; full schema in the
[configuration reference](../reference/config.md#protection-policy-file)):
the cash sweep (same-currency short-dated government bills) and currency
levelling (FX conversions repaying negative margin balances).

## What Canary sends, and when

- Standard builds list and preview rows only; transmitting orders requires the
  [trading build](orders.md), passing `trading.freeze`, exchange hours, live
  two-sided quotes, `[order_limits]` and Interactive Brokers (IBKR) WhatIf
  checks.
- Sweep orders buy or redeem bills in one currency without converting FX (per-order
  capped, with no daily/aggregate cap beyond your reserve). Levelling converts
  FX only to repay negative balances and can never be pre-authorised.
- Every order awaits manual approval unless `pre_authorised = ["cash_sweep"]` is
  set under `[cash]` and a standing authority is signed on a paired device via
  Canary Desk (private), in which case sweep orders wait their notice and full
  `[authority] veto_window` ([Pre-authorised buckets](protection.md#pre-authorised-buckets)).

## Cash sweep

Example `[cash.sweep]` configuration (values are illustrative; missing sizing
keys hold at `needs_your_number` rather than using hidden defaults, and daemon
upgrades seed new keys after a backup, previewable via
`canary policy ensure --dry-run`):

```toml
[cash]
pre_authorised = []

[cash.sweep]
enabled = true
mode = "active"              # "shadow" (default) lists non-submittable rows
reserve_floor_base = 10000.0 # base-currency cash reserve: max(floor,
reserve_pct_nlv = 10.0       #   pct of net liquidation value, NLV)
min_order_notional = 20000.0 # minimum buy in base currency
max_order_notional = 50000.0 # maximum buy/sale: max(notional,
max_order_pct_nlv = 10.0     #   pct of NLV)
order_step_base = 1000.0     # buys round down, redemptions round up
keep_cash = 5000.0           # per-currency native float
bills_exempt_from_trading_max_notional = true
no_buy_while_borrowed = true

[cash.sweep.currency.EUR]
isins = ["DE000BU0ZZ19", "FR0128ZZZZ13"]
keep_cash = 8000
```

- Eligible bills: USD uses public TreasuryDirect US T-bill listings; EUR
  (German Bubills / French BTFs), GBP (UK bills) and CAD (Canadian bills) use
  explicit `isins` lists (verify resolution via
  `canary market --symbol <ISIN-or-CUSIP> --type BILL`); other currencies stay
  cash.
- Free cash & holds: `min(trade-date cash, proven settled cash)` minus
  working/armed buys, `keep_cash` and reserve share. Unproven settlement holds
  at `settlement_unknown` ([Settlement evidence](cash-ledger.md)). Any working
  or unsettled FX conversion suspends sweep rows across all currencies.
  Shortfalls below required cash propose redeeming nearest-maturity bills.
  `canary proposals preview` prices regular-hours DAY limits fitting free cash
  inclusive of maximum WhatIf commission.

### Reserve and order sizing

Converted at broker ledger FX rates:
- Reserve: `max(reserve_floor_base, reserve_pct_nlv% * NLV)` (where `NLV` is net
  liquidation value) satisfied from base cash first, then withheld from non-base
  currencies before investing (never triggering cross-currency bill sales).
  Unreadable NLV when percentage keys are set holds all currencies.
- Bounds & cap exemption: buys require `>= min_order_notional` and `<= max(max_order_notional, max_order_pct_nlv% * NLV)`
  on `order_step_base` (redemptions share the upper bound with no minimum).
  `bills_exempt_from_trading_max_notional = true` lets same-currency sweep bill
  orders exceed `[order_limits]` up to the sweep cap (levelling never gets this
  exemption).
- Borrowing rules: `no_buy_while_borrowed = true` blocks bill buys across all
  currencies whenever any currency is negative (`currency_borrowed`) or
  unreadable (`borrowing_unknown`), while redemptions continue. Separately,
  `buy_stock_on_borrowed_currency = true` permits stock adds to borrow native
  currency when aggregate account free cash covers the purchase (attaching a
  confirmed warning without converting FX).

### Benefit estimate

Buy previews estimate net maturity gain over holding cash (face value minus
price, maximum WhatIf commission and foregone broker cash interest from Flex
`Interest Details (Tiers)`, [reporting setup](../start/reporting.md#sections-to-include)):
estimates `<= 0` refuse with `cash_sweep_no_net_gain`, missing Flex rates read
`unavailable` without blocking, and `min_net_gain` warns as `below_benchmark`.

In `canary proposals list --details`, currencies report `invest`, `redeem`,
`hold`, `no_instrument`, `settlement_unknown`, `needs_your_number`,
`universe_unavailable`, `instrument_unresolved`, `cash_unavailable`,
`equivalents_unclassified` or `bill_unit_mismatch` (margin unit check failed;
`tax_reviewed_at` is informational; set `enabled = false` and bump
`policy_version` to let bills mature to cash).

## Currency levelling

Levelling proposes regular-hours IDEALPRO DAY limit FX conversions (within
`max_slippage_bp` of live two-sided mid and inside `[order_limits]`) from
lower-yielding surplus currencies to repay negative balances exceeding
`trigger_base` up to `[0, cushion_base]` within `payback_days` using Flex
interest rates ([Set up broker reporting](../start/reporting.md)):

```toml
[cash.leveling]
enabled = true
trigger_base = 10000.0
cushion_base = 250.0
max_slippage_bp = 2.0
payback_days = 30

[cash.leveling.currency.USD]
deliberate_carry = true # leave negative USD untouched and never spend it
```

Inspect and execute repayment bundles from the CLI (`canary-trading` required
for `submit-bundle`; no Model Context Protocol (MCP) tools exist for bundles,
failed legs stop without auto-retry, and FX conversions may realise taxable
gains/losses):

```sh
canary proposals list --json
canary proposals prepare-bundle BUNDLE_ID REVISION
canary proposals submit-bundle --stdin
canary proposals bundle-status --bundle-ref-stdin
```

Legacy `[buckets.cash_sweep]` and `[authority] pre_authorised = ["cash_sweep"]`
entries migrate automatically to `[cash]` on daemon start after a backup
(duplicate old-and-new definitions fail validation).
