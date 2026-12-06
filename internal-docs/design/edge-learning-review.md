# Edge decision learning

Edge explains what happened to price after the owner's past trades, with
evidence context attached automatically. Read this before adding an observation
or a context link to `internal/edge`.

Edge does not grade skill, approve a trading policy or infer the intent behind a
trade.

State, checked against the code 2026-12-06 10:07 CET: `internal/edge` and its
CLI, MCP and web readers exist; the rules below were not re-verified one by one.

## Ownership

- The pure Edge engine owns coverage by action and direction, monthly samples,
  concentration, and comparisons of the same decisions across horizons.
- The daemon owns selection and the exact link to retained local protection
  records.
- The CLI, MCP and the web app render the typed result.

## Rules

- An observation names its action, direction, horizon, scored and eligible
  counts, and its evidence limits. It never becomes a strength, a drag or an
  instruction to change position size.
- Materiality gates are reporting filters, never trading-policy thresholds.
- Monthly totals and concentration are descriptive. They are not confidence
  estimates or proof of independent opportunities.
- A matched horizon comparison includes only changes scored at both endpoints
  and discloses the common sample.
- An unknown amount stays unknown. A known subtotal is never labelled complete
  coverage.
- An option position cycle needs exact-contract execution chronology and a
  reconciled quantity path from flat to flat. Strategy identity across contracts
  is not inferred. Incomplete openings, transfers and ambiguous fills are
  explicit exclusions.
- A cycle result never replaces the broker's realised and open P&L.
- Risk context needs an exact broker execution joined to one consistent local
  protection proposal. It describes local provenance, not broker-confirmed
  intent or proven effectiveness. A missing, conflicting or partial link assigns
  no purpose to a change and never changes the price arithmetic.
- Order and proposal reads each stop at 10,000 records. Reaching the cap
  withholds context; a prefix is never trusted. This can withhold valid context
  on a large history and cannot change a financial result.
- Results are the same under reordered evidence and after a reload.
