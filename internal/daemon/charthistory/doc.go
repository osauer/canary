// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package charthistory is the price history of one instrument, as charts and
// the reads built on them use it: market.history serves a saved price series
// before it needs an IBKR connection. The part owns acquisition,
// persistence and coverage; CLI, MCP and Desk only read. The record holds
// public market data and grants no account, valuation, decision or
// broker-write authority.
//
//   - Storage: one market_chart_history.current.v1 document per normalised
//     request contract and interval; resolved contract, pricing basis,
//     regular-hours convention and timestamp kind are checked before a merge.
//     Retention is five years plus one boundary day for daily data and twenty
//     observed venue dates for intraday data. Caps (corestore): 8,000 points
//     and 2 MiB per document, 750 documents, 512 MiB in total; only the
//     oldest-updated chart documents are evicted, and a reader then re-reads
//     through the bounded history request. A cache miss is never a missing
//     measurement. A read that changed nothing but its own time is not
//     stored: the time is kept in memory and laid over the stored document,
//     so every reader sees the last read, and a restart reads such a series
//     once more. A stored copy a day old is saved again all the same, which
//     keeps a series that is read all the time from being evicted.
//     A followed intraday series is stored at most once in thirty minutes
//     for its new bars. They are served from memory meanwhile and stored
//     when the reads end or the daemon stops in order; a crash loses them
//     until the next read. A series' first document, a full read and a
//     changed identity are stored at once.
//   - Refresh: tail reads overlap three calendar days; a full read runs every
//     seven days or when an older daily overlap changed. A full read refuses a
//     response that lacks a recorded session older than two days, so a thin
//     response cannot erase history; futures may lack up to a tenth of the
//     traded sessions if the latest five are present (IBKR serves dated
//     contracts patchily, about a year back). A changed older overlap is
//     withheld until a full read succeeds, and a missing prefix is never
//     satisfied by a tail. At most 64 series are followed; a new one replaces
//     the least recently asked and the log names it. Connector pacing and the
//     two-request limit stay binding; the worker is joined before the store
//     closes, and the bars it held back are stored in between.
//   - Selection: a 1D read whose newest bar precedes the selected day is
//     labelled the previous window until the day's first bar arrives (closed
//     venues, delayed feed). refresh_due means the record is behind and the
//     worker has had a whole cycle (thirty seconds plus four minutes); a
//     record inside its cycle or awaiting only its weekly full read is not
//     due. Unrecognised venues are never claimed calendar-complete, a daily
//     read is not certified final settlement, reading changes no evidence
//     clock, a cached record is returned when a refresh fails, and an uncached
//     request stays explicitly unavailable.
package charthistory
