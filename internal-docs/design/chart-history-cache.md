# Durable display history

`market.history` serves a saved price series before it needs an IBKR
connection. Read before changing the chart cache, its worker or the selection
metadata. State: built (2026-09-12; refresh rules corrected 2026-09-25).

The daemon owns acquisition, persistence and coverage; CLI, MCP and Desk are
readers. The cache holds public market data and grants no account, valuation,
decision or broker-write authority.

## Storage

- One `market_chart_history.current.v1` document per normalised request
  contract and interval. Resolved contract, pricing basis, regular-hours
  convention and timestamp kind are checked before a merge.
- A failed, cancelled or malformed response never overwrites the record.
- Retention: five years plus one boundary day for daily data; twenty observed
  venue dates for intraday data.
- Caps: 8,000 points and 2 MiB per document, 750 documents, 512 MiB of JSON in
  total. The oldest-updated chart documents are evicted; nothing else is.
- After an eviction a reader re-reads through the bounded history request. A
  cache miss is never a missing measurement.

## Refresh

- Tail reads overlap three calendar days. A full read runs every seven days or
  when an older daily overlap changed.
- A full read refuses a response that lacks a recorded session older than two
  days, so a thin response cannot erase history. Futures may lack up to a
  tenth of the traded sessions if the latest five are present, because IBKR
  serves dated contracts patchily and only about a year back.
- A changed older overlap is withheld until a full read succeeds. A missing
  prefix is never satisfied by a tail.
- The daemon follows at most 64 series; a new one replaces the least recently
  asked, and the log names the dropped series. Connector pacing and a
  two-request limit stay binding.
- The worker is cancelled and joined before the store closes
  (`TestMarketHistoryWorkerJoinsShutdown`).

## Selection

- A 1D read whose newest bar precedes the selected day is an answer, not a
  failure: it is labelled the previous window until the day's first bar
  arrives. This covers closed venues and IBKR's delayed feed.
- `refresh_due` means the record is behind and the worker has had a whole
  cycle (thirty seconds plus four minutes) to catch up. A record inside its
  cycle, or awaiting only its weekly full read, is not due.
- Unrecognised venues are never claimed calendar-complete, and a successful
  daily read is not certified final settlement.
- Reading the cache changes no evidence clock. A cached record is returned
  when a refresh fails; an uncached request stays explicitly unavailable.
