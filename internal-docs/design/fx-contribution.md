# FX contribution

FX contribution shows how much of the account's change in value came from
currency moves. `canary reporting fx` and the read-only MCP tool
`canary_reporting_fx` report it in the account's base currency, for the last
completed reporting day, week to date, month to date and year to date.

It is valuation attribution: it splits the change in the account's value
into a currency part and the rest. It is not realised currency P&L by tax
lot. Nothing is annualised.

```sh
canary reporting fx --backfill    # start or resume; returns progress at once
canary reporting fx --json        # cached evidence, periods and dated gaps
```

## Flex query sections

Flex queries are IBKR's configurable account statements. Enable these
sections in the existing Activity Flex query. The sections that
reconciliation and Edge need still apply
([reporting setup](../../docs/docs/start/reporting.md)).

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
  Activity, all fields. The net asset value (NAV) in base currency alone
  cannot establish the native currency of a lending liability.

## Acquisition

- With Flex enabled, the daemon fetches the current year's NAV calendar. It
  then fetches one report per broker reporting date, using the existing Flex
  credential and request lane. It creates no credential, query, connection or
  order.
- Only accepted files tagged for the active query and the current account
  count. Copying an XML report into the statement directory does not make it
  evidence.
- `--backfill` retries incomplete statements after the query has been
  corrected. The MCP tool cannot start acquisition.

## Calculation

The calculation works per currency `c`, with these terms:

- `B0` and `B1` are the opening and closing native book: trade-date cash,
  marked investments, accrued interest, and lending collateral less its
  return obligation.
- `x0` and `x1` convert one native unit to base.
- `A` is currency-conversion principal in each leg, without commission.
- `F` is external native capital, and `Fbase` its broker-reported base value.

```text
FX    = Σ B1 × (x1 − x0) + Σ (A + F) × x0 − Fbase
Other = Σ (B1 − B0 − A − F) × x0
NAV1 − NAV0 − Fbase = FX + Other
```

- Price and income interaction is allocated to FX. There is no separate
  "Price × FX" line.
- When a conversion executes at a rate different from the opening broker
  rate, the difference is FX. This holds on a day with unchanged closing
  rates too.
- Commissions enter the cash ledger once, outside conversion principal.
- Lending collateral and its obligation must pair in each currency. Paired
  collateral adds no FX contribution. Direct borrowing is unsupported.
- A day is certified only when the native book, cash ledger, accruals, rates
  and the NAV bridge reconcile. Anything Canary cannot classify leaves an
  explicit dated gap: an unknown cash type, a transfer, a corporate action, a
  missing rate.

## Consumer contract

The result is `canary-fx-v1`. It holds ascending `days`, four `periods`,
`method`, `base_currency`, the last completed `through`, and `backfill`
progress.

- Money is absent when unknown. An observed zero is present.
- A partial period shows its known days and omits the total. Missing dates
  are listed and must not be interpolated.
- `no_exposure` needs complete evidence and no gross foreign exposure at any
  time in the period, intraday conversions included. A hedged or net-zero
  currency book still has exposure.
- Desk (the owner's separate console) selects periods and draws Canary's
  daily values. Desk computes no attribution.

Tests use synthetic books and broker XML. Real statements and reconciliation
outputs never enter Git.
