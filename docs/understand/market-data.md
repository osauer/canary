# Market data and entitlements

Updated: 2026-12-06 10:16 CET

Quotes, option chains, Greeks and historical bars flow through your local
Interactive Brokers (IBKR) Trader Workstation (TWS) or IB Gateway session.
Real-time vs delayed status follows your IBKR market-data subscriptions; Canary
never caches entitlements across sessions, labels every feed state explicitly,
and blocks calculations that degraded quotes cannot support.

## What each data type is good enough for

| `DATA` | Meaning | Suitable for |
| --- | --- | --- |
| `live` | Real-time streaming ticks | Price-sensitive decisions: limit pricing, spreads, option Greeks. |
| `frozen` | Last recorded live quote after market close | Post-close accounting and review. |
| `delayed` | Venue-lagged 15-20 minute feed | Broad direction and level only; never order pricing. |
| `delayed-frozen` | Prior close on an unsubscribed symbol | Orientation only. |

- Delayed quotes carry `delayed_feed` and never report `quote_quality: firm`
  (reading `indicative`, `stale`, `wide` or `prev_close`). During market hours
  stocks and funds turn `stale` after 15 minutes (measured beyond the 20-minute
  delay allowance on delayed feeds).
- Indices have no embedded calculation-hours calendar and never turn `stale`;
  prior-close index ticks read `prev_close` (check `price_source` for intraday
  levels).
- `canary market` counts delayed quotes as covered (listed under `delayed`),
  whereas missing, errored or stale rows mark the response `partial`. Outside
  option hours, option chains report `DATA: closed` and move feed state to
  `feed_type`. Empty `DATA` means unknown, never `live`, and healthy transport
  in `canary data health` never upgrades delayed data to live.
- Dealer gamma accepts `live`, `frozen`, or uniformly `delayed` spot-and-chain
  snapshots, rejecting mixed feeds and `delayed-frozen`.

## Why a symbol reads delayed

- Missing subscription (IBKR code 354): Canary retries ordinary read quotes
  once in delayed mode, labels the result, and logs the refusal in
  `status.market_data_access` until retrying live 30 minutes later. Order-pricing
  quotes never fall back to delayed mode. Option subscriptions (e.g. OPRA) are
  separate from underlying equity subscriptions.
- Competing live session (IBKR code 10197): streaming live data under the same
  IBKR login in another TWS or mobile session downgrades the entire socket to
  delayed; close the competing session and reconnect
  ([Troubleshooting](../start/troubleshooting.md)).

## Entitlements by surface and zero-subscription coverage

| Surface | Required IBKR subscription |
| --- | --- |
| Position marks and quotes | Streaming market data for that listing |
| Option chains and exercise checks | Option market data for the class (e.g. OPRA) |
| Dealer gamma | Option market data for `SPX` and `SPY` (paced within your account's quote-line cap) |
| S&P 500 breadth and `canary technical` | Historical daily bars for the exchange |
| Exchange calendars | None (compiled in) |

Without subscriptions, account balances, holdings, cost basis, order history,
calendars and public external feeds continue unaffected. When IBKR refuses live
daily bars (code 354), Canary retries delayed daily bars for charts, mandate
series and strategy series; if neither is served, strategy entries hold,
dependent mandate verdicts report `unknown`, and Canary warns once per session.

## Non-broker public sources and VIX3M corroboration

The daemon fetches these daily series directly over HTTPS/FTP, tracking each
publisher's health independently of the gateway ([Sensors](sensors.md)):

| Data | Publisher | Consumer |
| --- | --- | --- |
| `VVIX` and `VIX3M` daily closes | Cboe | Regime volatility cluster |
| High-yield and investment-grade OAS | FRED | Regime credit-spread row |
| Commercial paper and 13-week T-bill rates | Federal Reserve, US Treasury | Regime funding row |
| Reg SHO threshold list, trade halts, earnings dates | Nasdaq | Market events and earnings rules |
| NYSE/Nasdaq historical SEC filing dates | Project website (weekday SEC build) | Expected earnings windows when unannounced |
| Short-stock availability and fee file | IBKR public FTP | Borrow fees and screens |
| Twice-monthly short interest | FINRA | `canary short-interest` |
| S&P 500 constituents and GICS sectors | Wikipedia | Breadth and sector allocation |
| Macro calendars and releases | BLS, BEA, Federal Reserve, NY Fed, ECB | `canary macro` |
| Government bill listings and bond metadata | TreasuryDirect, German Finance Agency, ECB, OpenFIGI | Cash-sweep bills and bond validation |

Because frozen gateways re-send their last `VIX3M` print without a trade
timestamp, `VIX3M` uses the broker tick in session and cross-checks against
Cboe's dated daily close outside Cboe's publication window
([regime dashboard contract](../internals/regime-dashboard.md#two-independent-vix3m-sources)).
Check `session_context` on any quote (`regular`, `closed`, `holiday`,
`early_close`, `unknown`) to distinguish an expected after-hours `frozen` quote
from an intraday feed stall ([Concepts](concepts.md#market-calendars)).
