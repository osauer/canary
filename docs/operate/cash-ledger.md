# Settlement evidence for the cash sweep

Updated: 2026-12-06 09:53 CET

The [cash sweep](cash.md#cash-sweep) invests only proven settled cash per
currency. Because Interactive Brokers (IBKR) account-wide settled totals do not
prove single-currency balances, any currency lacking per-currency settlement
evidence holds at `settlement_unknown`. Proving settled cash never authorises
an order ([Cash management](cash.md#what-canary-sends-and-when)).

## Inspect current settlement sources

Check per-currency settlement schedules, optional Web API balances and active
sweep blockers:

```sh
canary account --json           # settled_cash_schedule, cash_ledger, web_cash
canary proposals list --json    # cash_sweep per-currency status and hold reasons
```

- Trader Workstation (TWS) / IB Gateway settlement schedule (zero setup):
  accepted when the account download is complete and the schedule's final
  balance matches trade-date cash within 1 currency unit; settled cash is then
  the minimum balance across the schedule (otherwise `status: "held"` leaves
  the currency `settlement_unknown`).
- Optional local IBKR Web API ledger: if you already run an authenticated local
  Client Portal Gateway (or bearer-token file), point `[cash_ledger]` in
  `~/.config/ibkr/config.toml` at it and run `canary restart`:

  ```toml
  [cash_ledger]
  url = "https://localhost:5050/v1/api"
  ca_cert_file = "/absolute/private/path/client-portal-ca.pem"
  ```

  Keep `bearer_token_file` secrets outside `config.toml`. Canary issues only
  `GET /portfolio/accounts` and `GET /portfolio/{account}/ledger`, requires a
  matching account ID and broker timestamp <= 1 minute old, and uses
  `min(TWS trade-date cash, Web cash, Web settled cash)`. Because IBKR allows
  one session per username, verify that your Client Portal Gateway uses a
  dedicated second login ([IBKR multiple sessions](https://www.interactivebrokers.com/docs/web-api/authentication/multiple-sessions))
  before running both.
- Historical Activity Flex `Cash Report` (`accountId`, `currency`, `fromDate`,
  `toDate`, `endingCash`, `endingSettledCash`): populates an unverified
  `settlement_projection` display estimate only and never clears
  `settlement_unknown`.

## Other sweep holds and probes

Even with settled cash proven, bill orders hold if broker trading hours,
settlement routing or WhatIf maximum commission (`cash_sweep_fees_unknown`) are
missing ([Reserve and order sizing](cash.md#reserve-and-order-sizing),
[Benefit estimate](cash.md#benefit-estimate)). Run read-only field diagnostics
via `canary account --settlement-probe --json` or
`canary account --currency-settlement-probe --json`.
