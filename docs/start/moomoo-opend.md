# Canary with moomoo and Futu: experimental support

Updated: 2026-12-06 09:53 CET

Canary can read a moomoo or Futu account through OpenD (the local gateway
published by Futu and moomoo) instead of Interactive Brokers (IBKR). OpenD
mode is read-only: Canary compiles no order-placement, modification,
cancellation or staging path for OpenD, and holdings reads have not yet been
verified against a live funded account, so cross-check every figure in your
broker app.

## Set it up

1. Install OpenD, sign in, and complete Futu/moomoo's API questionnaire and
   agreement (Canary bundles no OpenD binary and never sees your credentials).
2. Configure `~/.config/ibkr/config.toml`:

   ```toml
   [broker]
   kind = "opend"
   ```

3. Run `canary restart`, then `canary status`.

If the login exposes a single real account, Canary selects it automatically. If
multiple accounts exist, set `[opend] account` to the target ID; simulated
accounts are selected only when pinned via `account`.

One daemon serves one broker. To run OpenD alongside an IBKR daemon, isolate a
second stack with distinct `XDG_CONFIG_HOME`, `XDG_STATE_HOME`,
`XDG_CACHE_HOME`, `XDG_RUNTIME_DIR` and `CANARY_SOCKET` values.

## Coverage and limitations

- Balances, stocks and ETFs: supported. Live Hong Kong and US quotes require
  matching OpenD market-data entitlements (`canary status` lists active
  permissions); unquoted holdings display OpenD's position mark.
- Options, futures and other asset classes: listed separately in native values
  without base-currency conversion, and excluded from exposure totals and risk
  rules.
- Foreign-currency conversion: derived from OpenD's aggregate account totals
  rather than a live FX quote; if no implied rate can be derived, the holding
  is marked unmeasured and rule checks decline to pass it.
- Regime, stress and market overview: OpenD supplies no VIX term structure,
  USD/JPY or SPX gamma, so Regime reads undefined, Stress evaluates stocks and
  ETFs with degraded market inputs, and `canary market` omits indices, futures
  and historical bars.
- Unavailable on OpenD: orders, daily P&L, Canary Edge, Flex reporting and
  reconciliation, market tape and `canary technical`.

## How far it has been tested

| Area | Tested against |
| --- | --- |
| Login, account discovery, market-data permissions, Hong Kong and US quotes | Live OpenD login |
| Quotes from other exchanges | Untested |
| Balances, holdings, order/fill history, implied FX, regime, stress, market overview | Loopback OpenD simulator (`pkg/futu/futusim`) |
| Futu accounts, and moomoo Singapore / Hong Kong accounts | Loopback OpenD simulator only |

Canary is unaffiliated with and unendorsed by moomoo or Futu.
