# Canary with an Interactive Brokers Hong Kong or Singapore account

Updated: 2026-12-06 09:58 CET

Installation, API ports and client IDs are identical across every Interactive
Brokers (IBKR) entity ([Install and first run](install.md)). What changes for
Hong Kong, Singapore, Tokyo or Sydney desks is base-currency display, explicit
exchange routing on The Stock Exchange of Hong Kong (SEHK) and Singapore
Exchange (SGX), cross-currency FX pairs, and Asian session timing. Live quotes
require the matching exchange subscription; otherwise Canary labels delayed
data ([Market data](../understand/market-data.md)).

## Base currency and symbol formatting

Account totals render in the base currency IBKR reports, while each position
carries its native currency (converted at broker exchange rates for book-wide
totals). Synthetic example:

```text
Account  DU0000000 · base=HKD · paper
  Net liquidation         HKD 1,842,310.55

  700
  Stock                      100 sh  HKD 352.60  HKD 401.80  +HKD 380.00 (+0.95%)     HKD 40,180.00   HKD 4,920.00
  D05
  Stock                     1000 sh   SGD 41.10   SGD 43.75  -SGD 250.00 (-0.57%)    SGD 43,750.00   SGD 2,650.00
```

IBKR strips leading zeros from Hong Kong stock codes (`00700` / `0700.HK`
becomes `700`) and formats JPY without minor units. The paired app formats
currency using device locale (`HK$1,842,310.55`).

## Looking up SEHK and SGX shares

Canary resolves bare symbols as US equities unless the account already holds
that contract, so pass the market or exchange explicitly:

```sh
canary technical 700,5,1299,9988 --market hk
canary technical D05,Z74,ES3 --market sg
canary market --symbol 700 --exchange SEHK --currency HKD --range 1M
canary market --symbol D05 --exchange SGX --currency SGD --range 1M
```

IBKR's `SMART` router rejects SEHK and SGX lookups (`no security definition`),
so `canary market` requires `--exchange SEHK` or `SGX` (Tokyo, Sydney and
European listings resolve via `SMART`). Relative strength compares native-currency
share returns against USD `SPY` unless `--benchmark` overrides it, so FX moves
enter the default reading.

## Orders

- SEHK and SGX orders route directly to their exchange as plain limit orders
  and respect local trading hours and lunch breaks; IBKR's Adaptive algorithm
  is `SMART`-only and is refused with that reason.
- Where IBKR reports a board lot size, stock additions must be whole multiples
  of that lot. Tick steps and margin come from IBKR's WhatIf preview.
- Cross-currency orders check `[order_limits]` using a live quote on IDEALPRO
  (IBKR's FX venue). IBKR lists no IDEALPRO pair for `HKD` or `SGD` against
  `NZD` or `CHF`, or for `SGD` against `CAD`, so previews requiring those pairs
  are refused.
- Canary's automated currency levelling ([Cash management](../operate/cash.md))
  does not convert `HKD` or `SGD`.

## Exchange calendars

Inspect upcoming sessions and holidays by market code:

```sh
canary calendar --market hk --days 5
canary calendar --market sg --date 2026-02-16
```

| `--market` | Exchange | Local regular session |
| --- | --- | --- |
| `hk` | Hong Kong cash equities (SEHK) | 09:30-12:00, 13:00-16:00 |
| `sg` | Singapore securities (SGX) | 09:00-12:00, 13:00-17:00 |
| `jp` | Tokyo cash equities (TSE) | 09:00-11:30, 12:30-15:30 |
| `au` | Australian Securities Exchange (ASX) | 10:00-16:00 |
| `cn` | Mainland China A-shares (SSE/SZSE) | 09:30-11:30, 13:00-15:00 |

Embedded calendars include half-days and holidays and return `unknown` past
their end date rather than guessing from weekdays
([coverage end dates](../understand/concepts.md#market-calendars)). Hong Kong
sessions since 23 September 2024 remain open during typhoon and rainstorm
warnings. Mainland A-shares trade via Stock Connect only when both Hong Kong
and mainland venues are open.

## Morning brief, statements and MCP hosts

Run `canary brief` roughly 15 minutes before your primary exchange opens. The
brief's `session` row tracks the exchange holding the largest share of your
equity and option value (`session ok hk_hkex · regular`). At an Asian morning,
Regime, S&P 500 breadth and SPX dealer gamma reflect the prior US close, and
listings outside US earnings feeds report earnings rules as `unknown` (never
`pass`), while stress, concentration, stops and exposure evaluate in your base
currency.

Gateway disconnects count as warnings during US, Xetra, London, Tokyo and Hong
Kong hours by default (plus SGX, ASX or Stock Connect when held), or for
explicitly configured markets:

```toml
[daemon]
log_markets = ["hk_hkex", "sg_sgx"]
```

Activity Flex reporting ([Set up broker reporting](reporting.md)) and the Model
Context Protocol (MCP) server (`canary mcp`) work identically across all IBKR
entities; see [Connect the LLM you already use](your-llm.md) for regional model
availability.
