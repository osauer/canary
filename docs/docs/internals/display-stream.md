# Continuous display stream

`canary market --watch --json` opens the read-only `display.subscribe` daemon
RPC and prints newline-delimited JSON for a console to render. The stream
grants no broker-write authority, persists nothing and re-evaluates no risk.
This page is for someone changing the stream, the connector locks it reads
under, or a consumer of its frames.

## Wire contract

- Each frame is a complete replacement snapshot of at most 512 KiB. A row or
  field absent from a frame removes the previous value.
- Every connection starts a random generation with an increasing sequence.
- The scope carries the proven account ID and mode. The RPC ends when the
  socket, the broker backend, the scope or portfolio readiness is lost; a
  consumer may then show earlier data only as no longer current.
- The daemon serves at most four display clients, each with at most 128 quote
  instruments. `truncated` marks instruments left out by the limit or by an
  incomplete subscription.
- Lines are acquired in order: held contracts, option underlyings, market
  references, then the saved watchlist (quote kind `watched`, key the symbol).
  A watched name the book already streams takes no second line, and a watchlist
  edit reaches a running stream without a reconnect.
- `emitted_at` is transport time. Each value carries the clock of its own
  source (`positions_at`, `valuation_at`, `unrealized_at`, the quote's
  price-receive time), so a frame is not a valuation at one instant.
- A bid, close or volume receipt never advances last-price freshness. Zero
  volume is an observation, not a gap.
- Position `daily_pnl` arrives from the broker in base currency. It is shown in
  the contract's currency through the daemon's current FX rate and withheld
  when no fresh rate exists.
- The stream builds neither bars nor a regular close from ticks.

## Lock order in the connector

The connector (`pkg/ibkr`) takes its locks in one order: publication, then the
inbound lease, then evidence. The reader goroutine takes the publication read
side before the inbound lease for every inbound frame, order frames included,
and no handler it calls takes publication again. A queued reconnect waits for
the publication write side and turns away every new reader, so a path that
holds the inbound lease while it asks for publication can stop the daemon.
`pkg/ibkr/reader_publication_order_test.go` holds this order.

A display capture copies account, portfolio and P&L state under that order and
releases it before copying quote caches, because a subscription operation may
hold the quote-cache lock while it waits for broker I/O. A final check on the
exact session rejects a capture that crossed a reconnect.

## Ownership and shutdown

- The connector owns the account, portfolio and P&L subscriptions and wakes
  display readers without blocking. The daemon coalesces wake-ups for 100 ms
  and never polls an idle cache.
- Quote subscriptions are shared with unary snapshot reads. Each hold is bound
  to the connector session that created it, so a release from a retired
  session cannot remove its replacement. Missing subscriptions are retried
  every 30 seconds.
- A frame write has a five-second deadline. Cancellation closes the client
  socket, releases every hold within three seconds, then joins the workers.
- `Server.Stop` refuses new display clients, then cancels and joins the active
  ones before it closes shared subscriptions, the connector or the stores.
- A consumer keeps only the newest frame. A frame creates no database write
  and no agent work, and a console that renders it computes no second ledger.
