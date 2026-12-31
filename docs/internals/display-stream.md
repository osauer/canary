# Continuous display stream

Updated: 2026-12-30 09:00 CET

`canary market --watch --json` opens the read-only `display.subscribe` daemon
RPC and emits newline-delimited JSON snapshots for live consoles. It grants no
broker-write authority, writes nothing to `daemon.db` and re-evaluates no risk.

## Wire contract

- Complete replacement frames (<= 512 KiB each) under a random connection
  generation and monotonic sequence; omitted rows/fields clear prior values.
- Bound to proven account ID and mode; ends immediately if socket, broker
  backend, account scope or portfolio readiness drops (consumers must mark
  retained frames stale).
- Capped at 4 concurrent display clients and 128 quote instruments per client
  (`truncated` flags omitted or unsubscribed instruments). Lines allocate in
  priority order: held contracts, option underlyings, market references, then
  saved watchlist (`watched`, deduplicated against held streams and updated live
  without reconnect).
- `emitted_at` marks transport time while values carry independent source clocks
  (`positions_at`, `valuation_at`, `unrealized_at`, quote last-price time; bid,
  close or volume ticks never advance last-price freshness, and zero volume is a
  valid observation). Position `daily_pnl` converts from base to contract
  currency via fresh daemon FX (withheld if stale), and no bars or closes are
  synthesised from ticks.

## Lock order in the connector

`pkg/ibkr` enforces strict lock acquisition order (`pkg/ibkr/reader_publication_order_test.go`):
`publication -> inbound lease -> evidence`. Inbound reader goroutines acquire
`publication` (read) before `inbound lease` on every frame, while queued
reconnects wait on `publication` (write), so acquiring `publication` while
holding `inbound lease` deadlocks the daemon. Display captures copy account,
portfolio and P&L state under that lock order, release it before reading quote
caches (which may block on subscription I/O), and re-verify exact session
identity before emitting.

## Ownership and shutdown

- `pkg/ibkr` owns account/portfolio/P&L streams and wakes display workers
  non-blockingly (coalesced over 100 ms with zero idle polling). Quote holds
  share unary-snapshot lines, bind to the creating connector session, and retry
  missing subscriptions every 30 seconds.
- Frame writes carry a 5-second deadline; cancellation closes the socket,
  releases holds within 3 seconds and joins workers. `Server.Stop` drains all
  display clients before closing shared subscriptions, connectors or stores.
