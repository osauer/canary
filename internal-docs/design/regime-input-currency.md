# Regime input currency

How a regime input says whether its reading is current, and what each answer
may do. For anyone changing regime freshness, the lifecycle's data-quality
gate, or a backtest over the decision corpus. Implemented 2026-07-31 as policy
`regime-currency-v1`; checked against the code 2026-12-06 09:56 CET. The
reader-facing description is "How inputs report currency" in
[regime-dashboard.md](../../docs/docs/internals/regime-dashboard.md); the
vocabulary is shared with [sensors.md](../../docs/docs/understand/sensors.md).

## Contract

Each input row carries one of five classes. A cluster's currency is derived
from its rows and is never the primitive: a consumer asks about the reading it
uses (the VIX day-change arms need the VIX leg only; the term ratio needs
VIX3M too).

The classes are `fresh`, `not_due` (window closed, no newer reading can
exist), `pending` (this period's refresh is in flight), `stale` (a known value
past its window, or a failed due refresh, inside an explicit tolerance;
degrades readiness) and `overdue` (a newer reading should exist; also missing
or untyped evidence; a defect).

- Only `fresh` earns a confirmation, the day-one fast path, or a streak
  session. The check is an allowlist (`RegimeCurrencyMayConfirm`,
  `internal/rpc/history_index.go`), so a class added later fails closed. A red
  that confirmed while `fresh` keeps it through its own `not_due` window
  (2026-11-22, see [regime-calibration.md](regime-calibration.md), Part 8).
- `not_due` and `pending` both require age within the cluster's served
  `max_age_seconds`; past it the cluster is `overdue`, so a dead feed serving
  its last value does not read healthy off-hours. One exception: a VVIX close
  on its dated `not_due` schedule is bounded by its next due time instead
  (`regimeRowWithinMaxAge`).
- `pending` needs the typed in-flight marker and the window. Without either
  it is `overdue`, so a hung compute still surfaces. Dealer gamma and breadth
  are the two inputs that use it.
- A failed in-session refresh is never `not_due`: that class is for a closed
  publication window, and for the VIX3M leg's `vix3mOpenGrace` from 09:31.
  The one row class served `stale` is the VIX3M carry inside its tolerance
  (decision C); past it the row is `overdue`.
- One defective or impaired cluster degrades readiness, caps confidence and is
  named in `lifecycle.governors[]`. The read is `data_quality` at the blank
  floor, below `RegimeVerdictFloor` ranked clusters, on a defect no cluster
  owns, when the stage's own evidence is not current, or when an outage hides
  a confirmation (regime-calibration.md, Part 2). A panic on a current SPY
  print at −7% or worse is exempt from the floor. A gamma blocked on
  open interest, model source or coverage is still a defect; only a
  cadence-only block is excused.
- The severity cap keeps the strict cluster test: a confirming cluster that
  is not current caps severity. Since 2026-11-22 one case is relaxed: a
  cluster holding its confirmation through its own `not_due` window caps only
  when fewer than two current clusters confirm
  (`regimeImpairedConfirmingClusters`, `internal/rpc/lifecycle.go`).
- The term-inversion tape co-sign keeps the whole vol cluster's test (it reads
  the ratio, so it depends on VIX3M); only the VIX day-change arms are scoped
  to the VIX leg.

## Decided policy (operator, 2026-07-31)

| | Decision | Value | Lives in |
|---|---|---|---|
| A | Gamma morning grace from the options open | 30 minutes | `gammaPublicationWindow`, `internal/daemon/gamma_handler.go` |
| B | Defective or impaired clusters at which the read blanks | 2 | `RegimeCurrencyBlankFloor`, `internal/rpc/lifecycle.go` |
| C | In-session VIX3M carry | VIX within 1% of the print, at most 15 minutes | `vix3mCarryMaxVIXMovePct`, `vix3mCarryMaxAge`, `internal/daemon/regime_indicators.go` |
| D | Readiness while gamma is `pending` | `ready`, the pending row disclosed | `BuildRegimeLifecycle` |

B was decided for defects and is applied to defects plus impairments, the
stricter reading. While a dark-witness warning is open only witness clusters
count toward it (regime-calibration.md, Part 8). Breadth's 90-minute
publication window after its post-close refresh reads `pending`, the same
word as gamma's, with unchanged authority.

## Policy version and the decision corpus

`RegimeCurrencyPolicyVersion` (`internal/rpc/history_index.go`) is stamped on
every regime decision event as `currency_policy`. A change to how a class is
assigned or consumed moves the daily fingerprint sequence, which is the
calibration corpus for every `pending_backtest` threshold.

- The corpus must be partitionable by policy version. A backtest never blends
  days either side of a cutover. Events without the field predate 2026-07-31.
- Bump the constant on every such change. Startup compares a stored decision
  line byte-for-byte only when it carries the current policy version
  (`internal/daemon/regime_projection_recovery.go`) and the current
  `regimeDecisionLineVersion`; a line from another version is bound by
  publication identity, so an upgrade still starts.

## Not built

The design named per-reading wire tokens (`vol.vix_term`, `vol.vix_tape` and
so on) as journal keys. They are not in the code; currency is served per row.
