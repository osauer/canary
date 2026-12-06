# Intraday account value

The daemon records the session's net liquidation path so a reader can draw it;
Desk's Portfolio header is the first reader. Read before changing
`internal/daemon/account_intraday.go` or the `account.intraday` method. State:
built; design record of 2026-10-26 21:00 CET.

- The series is display evidence only. It feeds no decision, risk-capital
  figure, Rulebook input or order path. The daemon owns it; adapters read.
- One sample per five-minute bucket from the session open, inside a US-equity
  regular or early-close session. IBKR refreshes account values about every
  three minutes, so a finer bucket would repeat values.
- A sample is taken only from a fresh account read (provenance `request`,
  never the cached fallback) with a finite positive value, a proven base
  currency and a concrete, unchanged broker scope.
- Nothing is interpolated or carried forward. An empty bucket stays empty, and
  a sample in another currency than the session's is dropped.
- One state document (`account_intraday`) keeps the two newest sessions with
  samples per opaque broker-scope fingerprint, for at most 4 scopes. It holds
  no account identity.
- `account.intraday` (`canary_account_intraday`, read-only) returns the
  current scope's sessions, newest first. `opening_value` is present only when
  the first point falls in the first bucket. An empty `sessions` list means
  nothing recorded yet, not a flat line.
- Readers break the line where two points are more than two buckets apart and
  label a session that is not today's by its date.
