# Market data and entitlements

Updated: 2026-12-06 10:16 CET

Which prices are real-time, which are delayed, and what each kind is good
enough for.

Quotes, option chains, Greeks and historical bars come through your own TWS
or IB Gateway session. A symbol that is real-time in TWS is real-time in
Canary, and one that TWS shows delayed is delayed here. No Canary setting
changes that; only your IBKR market-data subscriptions do. Canary labels each
value with the kind of data it is and refuses calculations the data cannot
support.

## What each data type is good enough for

Every quote reports the type the gateway delivered for that request.
Entitlements are never stored, so the same symbol can report differently in
two sessions.

| `DATA` | What it is | Use it for |
| --- | --- | --- |
| `live` | Streaming, current | Anything price-sensitive: a limit price, a spread, an option Greek. |
| `frozen` | The last recorded quote, sent once | Position accounting and review after hours. |
| `delayed` | 15 to 20 minutes old, by venue | Direction and rough level. Not a limit price. |
| `delayed-frozen` | The previous close | Orientation only. |

How to read the labels:

- A delayed quote is never `quote_quality: firm`. It reads `indicative`, or
  `stale`, `wide` or `prev_close`, and carries a `delayed_feed` warning.
- During market hours a stock or fund price is `stale` once it is more than
  15 minutes old. A delayed price is judged after allowing for the feed's
  20-minute lag.
- **An index is never called `stale`.** Canary has no session calendar for
  index calculation hours. An index served only its previous close during the
  day reads `prev_close`, and `canary market` counts it as covered. Check
  `price_source` if you need an intraday index level.
- `canary market` counts a delayed quote as covered and names it under
  `delayed`. A row with no price, an error or a stale quote makes the result
  `partial`.
- On option chains outside option hours the type reads `closed`, and the
  actual feed state moves to `feed_type`.
- An empty type means the gateway has not said yet. It is unknown, not live.
- The data-health indicator describes whether quotes arrive. A healthy feed
  does not make a delayed quote live.

Dealer gamma accepts `live`, `frozen`, or `delayed` when the spot and every
option price are delayed together. It refuses a mix and refuses
`delayed-frozen`.

## Why one symbol says delayed

**No subscription for that instrument.** IBKR answers with error 354. Canary
retries an ordinary quote once in delayed mode and serves the delayed price
with its label. `status.market_data_access` names the refusal until the next
live attempt 30 minutes later. It is a log of recent refusals, not a list of
your entitlements. Quotes used to price an order never take this fallback.

Options are a separate subscription from the underlying stock: a stock quote
can be live while its chain returns nothing.

**A competing live session.** If the same login streams live data elsewhere,
in TWS or a mobile app, the gateway answers with error 10197 and the whole
connection becomes delayed. Close the other session and reconnect.

[Troubleshooting](../start/troubleshooting.md) lists the symptoms.

## Which surfaces need which subscription

| Surface | Needs |
| --- | --- |
| Position marks and quotes | Market data for that instrument. |
| Option and exercise readings | Option market data for the class, typically OPRA. |
| Gamma | Option market data for SPX and SPY. |
| Breadth and `canary technical` | Historical daily bars for the exchange, a separate permission from streaming quotes. |
| Calendars | Nothing. They are embedded. |

Live quotes use the account's limited concurrent quote lines, so a wide chain
is requested in sequence.

## What works with no subscription

- Balances, holdings, cost basis and order history are account state, not
  market data. A position without a quote stays in the account; its missing
  quote is reported as expected.
- Calendars, and the published series below.
- Daily bars: when IBKR refuses a history read for want of the exchange's
  subscription, Canary reads the bars again in delayed mode for charts and
  for the mandate's and strategies' daily series. When IBKR serves neither,
  the strategy entry holds and names the cause, a mandate verdict that needs
  the series reads `unknown`, and Canary warns once per trading session.

## Data that does not come from the broker

The daemon reads these from their publishers over the internet. None needs an
IBKR subscription, each reports its own health ([Sensors](sensors.md)), and
each fails independently of the gateway.

| Data | Publisher | Used for |
| --- | --- | --- |
| VVIX and VIX3M daily closes | Cboe | The volatility rows of the regime result. |
| High-yield and investment-grade credit spreads | FRED | The credit-spread row. |
| Commercial paper and T-bill rates | Federal Reserve, US Treasury | The funding row. |
| Reg SHO threshold list, trade halts, earnings dates | Nasdaq | Market events and the earnings rules. |
| Past earnings reports of every NYSE and Nasdaq company | The project website, built each weekday from SEC filings | The expected date of a held name's next earnings while no source gives a published one. |
| Short-stock availability file | IBKR's public FTP host | Borrowing fees. |
| Short interest | FINRA | The short-interest screen. |
| S&P 500 constituents and sectors | Wikipedia | Breadth and sector allocation. |
| Release calendars and publications | BLS, BEA, Federal Reserve, New York Fed, ECB | `canary macro`. |
| Bill listings and identifier mapping | TreasuryDirect, OpenFIGI | The cash sweep's bills and held bonds. |

These are daily values, so their age is counted in sessions.

VIX3M uses both kinds. In session the broker's tick is the source. After
Cboe's publication window closes, the served value is Cboe's dated close and
the broker's reading is checked against it. The check exists because a
gateway in frozen mode re-sends its last price on request: a lapsed
subscription looks like a quiet market. The verdicts are in the
[regime dashboard contract](../internals/regime-dashboard.md#two-independent-vix3m-sources).

## When a quote looks wrong, read the session

A quote carries a `session_context` block when the calendar explains it: the
market, its state (`regular`, `closed`, `holiday`, `early_close` or
`unknown`) and the next open and close. A `frozen` quote at 20:00 New York is
normal; the same quote at 11:00 is worth investigating
([Concepts](concepts.md#market-calendars)).
