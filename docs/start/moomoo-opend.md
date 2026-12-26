# Canary with moomoo and Futu: experimental support

Updated: 2026-12-06 09:53 CET

After this page Canary reads a moomoo or Futu account through OpenD, the
gateway program moomoo and Futu publish, instead of Interactive Brokers.

On OpenD Canary only reads. It cannot place, change or cancel an order, and it
refuses if asked. Reading holdings has not been tested on a live account, so
check every figure against your broker.

## Set it up

1. Install OpenD yourself, log in, and complete its questionnaire and
   agreement. Canary does not include OpenD and never handles your password.
2. Add this to `~/.config/ibkr/config.toml`:

   ```toml
   [broker]
   kind = "opend"
   ```

3. Run `canary restart`, then `canary status`.

With one real account on the login, Canary uses it. With several, it uses none
and lists them; set `account` under `[opend]` to the id of the one you want. A
simulated account is used only when `account` names it.

One Canary daemon serves one broker. To use OpenD beside Interactive Brokers,
start a second daemon with its own `XDG_CONFIG_HOME`, `XDG_STATE_HOME`,
`XDG_CACHE_HOME`, `XDG_RUNTIME_DIR` and `CANARY_SOCKET`. It starts with default
policy files, not yours.

## How to read the numbers

- **Balances, stock and ETF positions.** Shown. Hong Kong and US quotes need
  the matching market-data permission on your login; `canary status` lists
  them by market. A holding without a quote shows the price OpenD reports with
  the holding, not a market quote.
- **Options, futures and everything else.** Listed separately at the value
  OpenD reports, not converted to the base currency. Exposure figures and the
  checks against your limits leave them out, so those figures do not cover the
  whole account.
- **Foreign-currency holdings.** Converted at a rate worked out from OpenD's
  own account totals, not a quoted rate; it can differ from the market rate.
  Where no rate can be worked out, the holding counts as not measured and the
  limit checks say they cannot judge it.
- **Regime and portfolio stress.** OpenD has no VIX term structure, USD/JPY or
  gamma, so the regime headline always reads as undefined and stress shows
  degraded inputs. Stress covers only the stocks and ETFs.
- **Market overview.** Prices for held names and the US ETF references only;
  index and futures rows are missing and there is no price history.

Not available on OpenD: orders, daily P&L, Edge, statement reporting and
reconciliation, the market tape and technical analysis. `canary status` lists
most of what is missing.

## How far it has been tested

| Area | Tested against |
| --- | --- |
| Login, finding the account, market-data permissions, Hong Kong and US quotes | A real login |
| Quotes from any other market | Not tested |
| Balances, holdings, order and fill history, currency conversion, regime, stress, market overview | A stand-in for OpenD written for Canary's tests |
| Futu accounts, and moomoo accounts in Singapore and Hong Kong | The same stand-in only |

Canary is not affiliated with or endorsed by moomoo or Futu.
