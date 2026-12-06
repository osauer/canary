# FX contribution

`canary reporting fx` and the read-only MCP tool `canary_reporting_fx` show
how much of the account's change in value came from currency moves, in the
account's base currency, for the last completed reporting day, week to date,
month to date and year to date. This page is for the person setting up the
Flex query and for anyone reading the numbers. It is valuation attribution,
not realised currency tax-lot P&L, and nothing is annualised.

```sh
canary reporting fx --backfill    # start or resume; returns progress at once
canary reporting fx --json        # cached evidence, periods and dated gaps
```

## Flex query sections

Enable these in the existing Activity Flex query. The Recon and Edge
requirements still apply.

- Net Asset Value Summary in Base: all component fields, daily totals,
  currency.
- Cash Report: all fields.
- Interest Accruals: all fields.
- Open Positions, Summary detail: currency, report date, contract id,
  quantity, multiplier, mark price, native position value.
- Conversion Rates: date, from and to currencies, rate.
- Trades, Execution detail: identifiers, report date, asset category, symbol,
  native quantity, proceeds and price, taxes, commission and its currency.
- Cash Transactions: identity, report date, type, native amount and currency,
  FX rate.
- Transfers and Corporate Actions.
- For lending balances: Securities Borrowed/Lent and Securities Borrowed/Lent
  Activity, all fields. Base NAV alone cannot establish the native currency of
  a lending liability.

## Acquisition

- With Flex enabled the daemon fetches the current year's NAV calendar, then
  one report per broker reporting date, on the existing Flex credential and
  request lane. It creates no credential, query, connection or order.
- Only accepted files tagged for the active query and current account count.
  Copying an XML report into the statement directory does not make it
  evidence.
- `--backfill` retries incomplete statements after a query correction. The MCP
  tool cannot start acquisition.

## Calculation

For currency `c`, `B0` and `B1` are the opening and closing native book:
trade-date cash, marked investments, accrued interest, and lending collateral
less its return obligation. `x0` and `x1` convert one native unit to base. `A`
is currency-conversion principal in each leg, without commission. `F` is
external native capital and `Fbase` its broker-reported base value.

```text
FX    = Σ B1 × (x1 − x0) + Σ (A + F) × x0 − Fbase
Other = Σ (B1 − B0 − A − F) × x0
NAV1 − NAV0 − Fbase = FX + Other
```

- Price and income interaction is allocated to FX; there is no separate
  "Price × FX" line.
- A conversion's execution-rate difference from the opening broker rate is FX,
  also on a day with unchanged closing rates. Commissions enter the cash
  ledger once, outside conversion principal.
- Lending collateral and its obligation must pair in each currency. Paired
  collateral adds no FX contribution. Direct borrowing is unsupported.
- A day is certified only when the native book, cash ledger, accruals, rates
  and the NAV bridge reconcile. Anything Canary cannot classify (an unknown
  cash type, a transfer, a corporate action, a missing rate) leaves an
  explicit dated gap.

## Consumer contract

The result is `canary-fx-v1`: ascending `days`, four `periods`, `method`,
`base_currency`, last completed `through`, and `backfill` progress.

- Money is absent when unknown. An observed zero is present.
- A partial period shows its known days and omits the total. Missing dates are
  listed and must not be interpolated.
- `no_exposure` needs complete evidence and no gross foreign exposure at any
  time in the period, intraday conversions included. A hedged or net-zero
  currency book still has exposure.
- Desk selects periods and draws Canary's daily values. It computes no
  attribution.

Tests use synthetic books and broker XML. Real statements and reconciliation
outputs never enter Git.
