# Gamma cache persistence

Updated: 2026-12-06 10:14 CET

The dealer-gamma compute fans out across the SPY and SPX option chains and can
take several minutes. Its result is valid for one New York trading session, so
the daemon keeps it in `daemon.db` and a restart during the day does not
repeat the compute. This page is for someone changing the gamma store
(`internal/daemon/gammastore/gamma_zero_store.go`, `internal/daemon/gamma_zero_cache.go`).
[Concepts](../understand/concepts.md) explains what the numbers mean.

## What is stored

- One current-state document per scope, replaced by compare-and-swap on each
  successful compute.
- One immutable observation per successful compute, kept for research and
  calibration. An observation never becomes current state on its own.

Both live in `daemon.db`. There is no file fallback: a persistence failure is
reported through storage health and the cache stays cold.

## Scopes

The three scopes are `spy+spx` (read by Regime and the dashboard), `spy` and
`spx` (internal diagnostics). Each has its own key,
`market/gamma/zero/<scope>`, so a single-index diagnostic can never overwrite
the combined result.

## Invalidation

The stored document has this shape:

```json
{
  "version": 1,
  "session_key": "2026-05-22",
  "scope": "spy+spx",
  "method": "bs-gamma-profile-v4-local-sign-class-skew",
  "result": { "...": "rpc.GammaZeroComputed" }
}
```

A document is discarded, and the cache starts cold, when any of these holds:

- `version` is not 1;
- `session_key` is not today's New York session date;
- `scope` does not match the key it was read from;
- `method` is not the current method token.

The store never migrates or reinterprets an old result; a method change
recomputes from broker data. There is no background deletion, no automatic
repair and no second file log. The invalidation rules stay in the gamma store,
not in a shared cache layer, so they can be audited in one place.

## Serving is not ranking

A result served after the session closed, or after a failed refresh, stays
readable. Its `quality.rankability` is then `context_only`, `blocked` or
`unavailable`, and only a `rankable` result can confirm a Regime or Stress
state. Rankability is decided when a snapshot is served, not when the result
is stored.

One repair exists for a database with no current gamma document: the daemon
may validate the newest imported legacy observation and promote a copy with
`authority_provenance=recovered_legacy_observation`. The copy is context only
until a fresh compute replaces it.

## Option-input collection

Each option subscription waits for the broker's model volatility and for open
interest inside one 2.25-second window. Early open interest does not end the
wait for the model; after a prompt model tick, missing open interest waits at
most 750 milliseconds more. Missing open interest is unknown, never zero.
