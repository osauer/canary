# Cash management

Updated: 2026-12-06 11:15 CET

After this page you can switch on the cash sweep, which buys short government
bills with idle cash in the same currency, and currency leveling, which
converts cash to repay a borrowed currency. You will know what each may send
to the broker and what waits for you.

Both are off by default. Both live in the `[cash]` section of the protection
policy file (`~/.config/ibkr/policies/protection-policy.toml`), and every
change takes effect only after you raise `policy_version`. Every key is listed
in the [configuration reference](../reference/config.md#protection-policy-file).

## What Canary sends, and when

- The standard build sends nothing. It lists and previews cash rows; placing
  one needs the [trading build](orders.md).
- A sweep row buys or sells one bill in its own currency. It never converts
  currency. A leveling row converts currency only to reduce a negative
  balance.
- Each order is sent only after you approve it. The one exception is the
  sweep: with `pre_authorised = ["cash_sweep"]` under `[cash]` and a standing
  authority signed on a paired device
  ([Pre-authorised buckets](protection.md#pre-authorised-buckets)), the daemon
  places the sweep's bill buys and redemptions itself after a notice and the
  full `[authority] veto_window`. Only Canary Desk, a private project, can
  sign that authority, so in an open-source install every row waits for you.
- Currency leveling cannot be pre-authorised. You approve each repayment.
- Every cash order passes the same gates as any proposal: trading freeze,
  authority, the market's session, a live two-sided quote read during the
  preview, the order cap of `[order_limits]` and the broker's WhatIf check.
- The sweep has a per-order cap and no daily or total budget. Repeated
  approved orders can invest all free cash down to the reserve.

## Cash sweep

```toml
[cash]
pre_authorised = []          # ["cash_sweep"]: see above

[cash.sweep]
enabled = true
mode = "active"              # shadow (default) lists rows that cannot be previewed or sent
reserve_floor_base = 10000.0 # reserve kept as cash: the largest of this,
reserve_pct_nlv = 10.0       #   this percent of net liquidation value (NLV)
min_order_notional = 20000.0 # smallest buy, in base currency
max_order_notional = 50000.0 # largest order: the larger of this
max_order_pct_nlv = 10.0     #   and this percent of NLV
order_step_base = 1000.0     # buys round down to this step, redemptions up
keep_cash = 5000.0           # float kept in each currency, in its own unit
bills_exempt_from_trading_max_notional = true
no_buy_while_borrowed = true

[cash.sweep.currency.EUR]
isins = ["DE000BU0ZZ19", "FR0128ZZZZ13"]  # the bills the sweep may buy
keep_cash = 8000
```

The figures are examples. Canary never falls back to a built-in sizing
number: while a key is missing the sweep holds at `needs_your_number` and
names the key. The daemon writes missing keys into an existing `[cash.sweep]`
table at its next start, after a backup; `canary policy ensure --dry-run`
shows the change first.

**Which bills.** By default USD buys US Treasury bills, EUR German Bubills
and French BTFs, GBP UK bills and CAD Canadian bills; every other currency
stays cash. USD bills come from TreasuryDirect's public list. For EUR, GBP
and CAD you list the bills by ISIN as above. Check that the broker resolves
and quotes one with `canary market --symbol <ISIN-or-CUSIP> --type BILL`.

**How much is free.** Per currency, cash is the lower of trade-date cash and
settled cash. Free cash is that amount less working and armed buys, less
`keep_cash`, less the reserve. Above `min_order_notional` the sweep proposes
one buy, held to the order cap. When cash falls below what must be kept, it
proposes selling the nearest maturity to cover the gap. A sale is held to the
same cap and the next cycle sells the rest. While a currency conversion works
at the broker, in either direction, Canary cannot say what any currency has
committed, and the sweep lists no row in any currency. A conversion that
filled holds the sweep the same way until it has settled.

**Settled cash must be proven** per currency. Without proof the currency
holds at `settlement_unknown`, and waiting does not clear it; see
[Settlement evidence](cash-ledger.md).

**Preview.** `canary proposals preview` prices the bill as a DAY limit order
in regular hours. Principal plus the broker's maximum commission must fit
free cash. The row's key names its bill, so you approve the bill you saw.

### Reserve and order sizing

All figures are in the account's base currency at the broker's ledger rate.

- **Reserve.** The larger of `reserve_floor_base` and `reserve_pct_nlv`
  percent of NLV stays as cash. It is held in the base currency first; what
  base cash cannot hold is kept back in other currencies before they invest.
  A shortfall never makes another currency sell.
- **Order bounds.** A buy is at least `min_order_notional` and at most the
  larger of `max_order_notional` and `max_order_pct_nlv` percent of NLV, on
  the `order_step_base` grid. A sale has the same upper bound and no
  minimum.
- **NLV unreadable.** When a percentage is set and NLV cannot be read, every
  currency holds and nothing is bought or sold.
- **Trading-cap exemption.** With `bills_exempt_from_trading_max_notional =
  true`, a same-currency bill order of the sweep may exceed the
  `[order_limits]` order cap, up to the sweep's own cap and never beyond.
  No other cash order has this exemption: a leveling conversion keeps the
  `[order_limits]` cap. Without the key the exemption is off.
- **No buys while borrowed.** With `no_buy_while_borrowed = true`, no bill is
  bought in any currency while any currency's cash is negative, because the
  loan usually costs more than a bill earns. Rows stay listed with
  `currency_borrowed`. Under the same key, a currency whose cash cannot be
  read holds every buy with `borrowing_unknown`. Sales still go ahead in both
  cases. With the key false or missing, neither holds a buy.
- **Stock adds on borrowed currency.** With `buy_stock_on_borrowed_currency =
  true`, a stock add may borrow the shortfall in its own currency while the
  account's free cash across all currencies covers the purchase. The order
  carries a warning naming the borrowed amount, which you confirm with the
  order. Canary does not convert; IBKR charges interest until you do.

### Benefit estimate

Each buy preview estimates what the bill earns over leaving the cash at the
broker: face value at maturity, less the purchase price, less the broker's
maximum commission, less the interest the cash would have earned. The
interest rate is the broker's own, read from your Flex statement (the optional
**Interest Details (Tiers)** section in
[Set up broker reporting](../start/reporting.md#sections-to-include)).

- An estimate of zero or less refuses the buy with `cash_sweep_no_net_gain`.
- An estimate Canary cannot calculate reads `unavailable` and does not hold
  the buy. You can still approve it, and a pre-authorised sweep still places
  it.
- `min_net_gain` is advisory: a lower estimate reads `below_benchmark` and
  changes nothing else.

### Reading the sweep

`canary proposals list --details` shows one line per currency under *Cash
sweep*, each with a state and a reason. `invest` and `redeem` have a row to
preview; `hold` and `no_instrument` need nothing. The others name what is
missing: `settlement_unknown` (above), `needs_your_number` (write the key),
`universe_unavailable` (list `isins`), `instrument_unresolved` (no listed
bill resolved with a quote), `cash_unavailable` (no current broker ledger;
never read as zero) and `equivalents_unclassified` (a held bond or bill could
not be classified).

A row blocked by `bill_unit_mismatch` means the broker's margin figure did
not match the assumed bill unit; that bill's buys stay blocked until a
preview checks clean. Without `tax_reviewed_at` each row says the tax
treatment is not yet confirmed; this blocks nothing. To stop the sweep, set
`enabled = false` and raise `policy_version`; held bills mature to cash.

## Currency leveling

A negative cash balance in one currency is a margin loan. Leveling proposes
conversions that repay it to between zero and a small cushion, paid from
currencies whose cash earns less than the loan costs.

```toml
[cash.leveling]
enabled = true
trigger_base = 10000.0  # repay only a loan larger than this, in base currency
cushion_base = 250.0    # land at most this far above zero; a payer keeps this much
max_slippage_bp = 2.0   # limit at most this far from the live mid
payback_days = 30       # a conversion must earn back its worst-case cost within this

[cash.leveling.currency.USD]
deliberate_carry = true # keep USD negative on purpose: never repaid, never pays
```

A missing number holds leveling at `needs_your_number`. Interest rates come
from your broker statements ([Set up broker reporting](../start/reporting.md));
without them leveling holds and says so.

Each conversion is a limit DAY order on IDEALPRO, IBKR's currency market,
priced at most `max_slippage_bp` from the live mid. It refuses on a stale,
one-sided or too-wide quote, and outside IDEALPRO hours. A repayment's
conversions together stay within the `[order_limits]` order cap; the next
cycle proposes the rest.

A loan's conversions form one repayment, approved as a whole:

```sh
canary proposals list --json   # currency_leveling.bundles[].id and .revision
canary proposals prepare-bundle BUNDLE_ID REVISION
```

`prepare-bundle` previews every conversion against a live quote and prints
the exact terms: each order and limit, what it pays and receives, and where
the loan lands. It sends nothing. In the trading build,
`canary proposals submit-bundle --stdin` sends the prepared repayment once.
It refuses terms other than the prepared ones, rechecks every conversion, and
stops at the first that is not sent. Nothing resends the rest; the next cycle
plans what remains as a new repayment for you to approve. If the answer does
not arrive, `canary proposals bundle-status --bundle-ref-stdin` reads what
happened and sends nothing. The MCP tools carry none of these commands.

Each row says why it holds. While a conversion works at the broker, the sweep
holds too, in every currency. A loan smaller than `trigger_base` stays, and with
`no_buy_while_borrowed` the sweep's buys wait until you repay it yourself.

A conversion can realise a taxable currency gain or loss. Canary keeps no tax
setting for it; ask your adviser.

## Files written by older versions

Canary still reads `[buckets.cash_sweep]` and `cash_sweep` under `[authority]
pre_authorised`, and moves them to `[cash]` at the next daemon start, after a
backup. A file that writes the sweep in both places is refused until one is
removed.
