# Settlement evidence for the cash sweep

Updated: 2026-12-06 09:53 CET

After this page you can tell why a currency in the
[cash sweep](cash.md#cash-sweep) reads `settlement_unknown`, and clear it.

The sweep invests only cash that has settled, per currency. The broker's
account-wide settled total does not prove one currency's balance, so Canary
needs a per-currency reading from one of two sources. Without one the
currency holds. Evidence never authorises an order: every sweep order still
needs your approval or the pre-authorisation described in
[Cash management](cash.md#what-canary-sends-and-when).

## Check what Canary has

```sh
canary account --json           # settled_cash_schedule per currency; cash_ledger; web_cash
canary proposals list --json    # cash_sweep status: which currencies still hold, and why
```

## TWS settlement schedule

Nothing to configure. TWS and IB Gateway report settled cash per currency by
settlement date on the account stream Canary already reads. In
`canary account --json` each currency carries `settled_cash_schedule` with a
`status`. Canary accepts a schedule only when the account download is
complete and the schedule's final balance agrees with trade-date cash to
within one currency unit. The lowest balance on the schedule then counts as
settled cash. Otherwise `status` is `held` with a `reason`, and the currency
stays `settlement_unknown`.

## Optional live Web API ledger

If you already run an authenticated IBKR Web API session, such as a local
Client Portal Gateway, Canary can read per-currency cash from it:

```toml
# ~/.config/ibkr/config.toml
[cash_ledger]
url = "https://localhost:5050/v1/api"
ca_cert_file = "/absolute/private/path/client-portal-ca.pem"
```

Use the port and certificate of the gateway you run; there is no default and
no discovery. `bearer_token_file` can instead name a private file holding the
bearer token of a direct Web API session. Keep credentials out of the TOML.
Restart Canary afterwards (`canary restart`).

- Canary makes two requests only: `GET /portfolio/accounts` and
  `GET /portfolio/{account}/ledger`. It never logs in, keeps a session alive,
  changes mode or sends an order through this connection.
- A reading counts only when it names the same account as TWS, carries the
  currency, cash balance, settled balance and the broker's timestamp, and is
  at most one minute old. A failed read never revives an older balance.
- Usable cash is the lowest of TWS trade-date cash, Web cash and Web settled
  cash.
- **Session risk.** IBKR allows one brokerage session per username across
  TWS, Client Portal and its other services. A Client Portal login can
  displace the TWS session Canary depends on. Check how your gateway
  authenticates before running both, or use a second username as IBKR
  describes in
  [multiple sessions](https://www.interactivebrokers.com/docs/web-api/authentication/multiple-sessions).

## Historical Flex baseline

Adding **Cash Report** to your Activity Flex Query (fields `accountId`,
`currency`, `fromDate`, `toDate`, `endingCash`, `endingSettledCash`) lets
Canary show an estimate as `settlement_projection`. The estimate is labelled
unverified and never clears `settlement_unknown`: a statement cannot see
trades made elsewhere, transfers or fees since it was written.

## Other holds on a sweep order

Settled cash is one input. A bill order also needs the bill's trading hours
from the broker, a known settlement route and an exact maximum commission
from the broker's WhatIf check. A missing commission bound holds the order at
`cash_sweep_fees_unknown`. Sizing and the benefit estimate are described
under [Reserve and order sizing](cash.md#reserve-and-order-sizing) and
[Benefit estimate](cash.md#benefit-estimate).

## Diagnostics

`canary account --settlement-probe --json` and
`canary account --currency-settlement-probe --json` each run one extra
read-only request on the existing connection and report which settled-cash
fields the broker returned. They return no balances and change nothing the
sweep relies on.
