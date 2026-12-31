# Gamma cache persistence

Updated: 2026-12-06 10:14 CET

Dealer-gamma calculations fan out across Interactive Brokers (IBKR) `SPY` and
`SPX` option chains over several minutes and remain valid for one New York
session, so `internal/daemon/gammastore` and `internal/daemon/gammazero` persist
results in `daemon.db` across intraday restarts ([Concepts](../understand/concepts.md)
covers interpretation).

## Storage, scopes and invalidation

Each successful compute writes two records to `daemon.db` (with no filesystem
fallback; write errors surface in storage health and leave the cache cold):
1. Compare-and-swap replacement of the current-state document under
   `market/gamma/zero/<scope>`, where `<scope>` is `spy+spx` (served to Regime
   and brief) or isolated diagnostic scopes `spy` / `spx`.
2. An immutable research observation (never auto-promoted except once on an
   empty current-state table from a validated legacy import tagged
   `authority_provenance=recovered_legacy_observation`, served only as
   context until a fresh compute completes).

```json
{
  "version": 1,
  "session_key": "2026-05-22",
  "scope": "spy+spx",
  "method": "bs-gamma-profile-v4-local-sign-class-skew",
  "result": { "...": "rpc.GammaZeroComputed" }
}
```

Cached documents are discarded (starting cold without migration) whenever
`version != 1`, `session_key` differs from today's New York session, `scope`
mismatches its key, or `method` differs from the compiled method token.

## Rankability vs serving, and option-input window

Serving a cached result never implies voting eligibility: rankability
(`quality.rankability`: `rankable`, `context_only`, `blocked` or `unavailable`)
is evaluated at read time, and only `rankable` snapshots vote in Regime or
Stress. During chain collection, each option line waits up to `2.25s` for model
implied volatility and open interest (after a prompt model tick, missing open
interest waits at most `750ms` more; absent open interest stays unknown, never
zero).
