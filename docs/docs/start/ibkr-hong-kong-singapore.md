# Canary with an Interactive Brokers Hong Kong or Singapore account

Updated: 2026-12-06 09:58 CET

After this page you can read and trade SEHK and SGX shares through Canary and know what differs when the account's base currency is Hong Kong dollars, Singapore dollars or yen. Installation does not differ: the API, the ports and the client ID are the same for every IBKR entity, so follow [Install and first run](install.md).

Market data for Hong Kong, Singapore and Tokyo listings is live only where your account has that exchange's subscription. Otherwise Canary shows the broker's delayed data and labels it; see [Market data](../understand/market-data.md).

## Base currency

Every account figure is shown in the account's base currency as IBKR names it, and every position row carries its own currency. The figures below are synthetic.

```text
Account  DU0000000 · base=HKD · paper
  Net liquidation         HKD 1,842,310.55

  700
  Stock                      100 sh  HKD 352.60  HKD 401.80  +HKD 380.00 (+0.95%)     HKD 40,180.00   HKD 4,920.00
  D05
  Stock                     1000 sh   SGD 41.10   SGD 43.75  -SGD 250.00 (-0.57%)    SGD 43,750.00   SGD 2,650.00
```

IBKR's symbols drop the leading zeros of a Hong Kong stock code, so 00700 (0700.HK) appears as `700`. Yen is shown without minor units. The paired app formats money with your device's locale, so the same figure may read `HK$1,842,310.55` there. Values in another currency are converted at the exchange rates the broker reports.

## Looking up a Hong Kong or Singapore share

Name the market. Canary treats a bare symbol as a US stock unless your account already holds that share, so `canary technical 700` asks for a US stock called 700, and a code that is also a US ticker returns the US company.

```sh
canary technical 700,5,1299,9988 --market hk
canary technical D05,Z74,ES3 --market sg
canary market --symbol 700 --exchange SEHK --currency HKD --range 1M
canary market --symbol D05 --exchange SGX --currency SGD --range 1M
```

`canary market` needs the exchange and currency spelled out. IBKR's automatic router, SMART, refused every SEHK and SGX listing tested, so `--exchange SMART` fails with `no security definition`. Tokyo, Sydney and European listings can be read through SMART.

Relative strength compares the share's return in its own currency with SPY's in US dollars unless you set `--benchmark`, so exchange-rate moves are part of the figure.

## Orders

- An order for an SEHK or SGX share goes to its own exchange. The preview names the exchange and is judged on that market's hours, lunch break included.
- These orders go as plain limit orders. IBKR's Adaptive algorithm runs only on SMART, and asking for it is refused with the reason.
- Where IBKR states a share's lot size, a stock addition must be a whole number of lots. A smaller or uneven quantity is held and the lot is named.
- IBKR decides the rest, such as price steps, in its answer to the preview. Read that answer before you confirm.
- A cross-currency order is checked against your per-order limit with a live quote from IDEALPRO, IBKR's currency market. IBKR lists no pair for HKD or SGD against NZD or CHF, or for SGD against CAD, so an order that needs one is refused and the preview names the reason.
- Canary does not convert HKD or SGD for you. The currency conversions in [Cash](../operate/cash.md) cover other currencies.

## Exchange calendars

```sh
canary calendar --market hk --days 5
canary calendar --market sg --date 2026-02-16
```

| `--market` | Exchange | Local session |
| --- | --- | --- |
| `hk` | Hong Kong cash equities | 09:30–12:00, 13:00–16:00 |
| `sg` | Singapore securities | 09:00–12:00, 13:00–17:00 |
| `jp` | Tokyo cash equities | 09:00–11:30, 12:30–15:30 |
| `au` | ASX cash equities | 10:00–16:00 |
| `cn` | Mainland China A-shares | 09:30–11:30, 13:00–15:00 |

The calendars carry half days and holidays. A date after a calendar's last covered day reads `unknown`; it is never guessed from the weekday. [Market calendars](../understand/concepts.md#market-calendars) gives the date each calendar ends. Since 23 September 2024 Hong Kong trades through typhoon and rainstorm warnings, so those days show as regular sessions. A-shares reach an IBKR account through Stock Connect, which trades only when both Hong Kong and the mainland are open; check the HKEX Stock Connect calendar near a holiday.

## The brief at an Asian morning

Run `canary brief` about fifteen minutes before your exchange opens. Its session row follows the exchange that holds the largest share of your stock and option value, so a book of SEHK and SGX shares reads `session ok hk_hkex · regular` on a Hong Kong morning.

At that hour the US session closed a few hours earlier. The regime read, S&P 500 breadth and SPX dealer gamma describe the US market that just closed, not your exchange. A rule that needs an earnings date reads `unknown` for a listing the earnings providers do not cover, never `pass`. Portfolio stress, concentration, protection coverage and the rulebook's size and exposure rules work on any listing, in your base currency.

A lost gateway connection counts as a warning only during market hours. The US, Xetra, London, Tokyo and Hong Kong sessions count by default, and a position on SGX, the ASX or Stock Connect adds that market's hours. To declare them yourself:

```toml
[daemon]
log_markets = ["hk_hkex", "sg_sgx"]
```

## Statements and AI hosts

The Activity Flex Query in [Set up broker reporting](reporting.md) is the same for every IBKR entity, and its reports are read in your base currency. `canary mcp` works the same on these accounts: see [Connect your account to the LLM you already use](your-llm.md), which also notes where Claude is not offered, and [Agentic trading](agentic-trading.md).

When a word or figure reads wrong for your market, open an issue on GitHub and name the exchange and the base currency.
