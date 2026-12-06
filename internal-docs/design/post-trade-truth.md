# Post-trade truth (phase 3a): Flex ingestion and reconciliation

The daemon fetches IBKR Flex statements daily and reconciles the declared
capital ledger against them. This page is the post-trade authority contract
named by [the harness guide](../guides/trading-harness-development.md),
beside [risk-policy.md](risk-policy.md). State at 2026-12-06 10:05 CET: built
and live since 2026-07-13; statement flows authoritative since risk-policy v3
(2026-07-18). The operator's procedure is in
`docs/docs/operate/daily-desk.md`.

Code: `internal/flexstmt` (pure parser), `internal/daemon/flex_fetch.go`,
`recon_engine.go`, `recon_auto_extend.go`.

## Contract

- Broker truth for flows and daily equity is the Flex statement. The declared
  capital-event ledger and the order journal are claims and intent, never
  truth.
- Everything here is read-only toward the broker. It touches no order path,
  submit eligibility, blocker, freeze, pin or token.
- Statement content is untrusted data. Extraction is typed; an unknown line
  type becomes an `uncategorized` exception, never a silent drop and never an
  action.
- Missing data never improves the picture: a missing statement, a parser gap
  or an ambiguous match degrades visibly.
- Two candidate matches for one line is an exception, never a best pick.
- Reconcile and every resolution verb are human-only. A dismissal carries the
  report id.
- Recon is deferred from MCP: sign-off and dismissal are human governance
  acts, and the read view is CLI-first (`canary recon`).
- The Flex token lives in its own file (`~/.config/ibkr/flex-token`, mode
  0600, path set under `[flex]`). It never appears in config.toml, settings,
  RPC results, logs, journals or errors, and agent sessions must not read it.
  Settings show only `flex.configured`. An expired token reads as statement
  source `unavailable` with a renewal message; renewal is a human act at IBKR.
- Raw XML is kept immutably under `~/.local/state/ibkr/statements/`, one file
  per fetch, so every report can be reproduced.
- Each retained response is bound to a fingerprint of the configured Flex
  query id. Output of another or unknown query cannot satisfy Recon or Edge
  until refetched under the current query.
- A newer broker generation supersedes; a strictly older one is rejected so
  cached data cannot roll a report back. Restatements supersede by account-day
  and line id, and superseded lines are kept marked.
- Parsed statements are reused only after hashing the current file bytes.
  Name, size, time or generation never establish a match.
- Edge reads the typed SQLite projection of the active query generation in one
  read transaction. The XML remains evidence; the projection is the analytical
  authority.

## Decisions

Operator, 2026-07-13:

1. Ingestion is a Flex Web Service pull by the daemon, chosen over a file
   drop.
2. Cadence is daily.
3. The reconcile gate is required from day one, with no shadow period.
   `canary policy capital-event reconcile --report <id>` refuses without a
   report that exists, is fresh and has zero unresolved exceptions. The escape
   during a statement outage is a one-shot override on
   `capital.max_unreconciled_days`, journaled and expiring, never a soft mode.
4. Still unapproved: strategy-attribution tagging, the 3b measurement reports
   (drawdown attribution, execution quality, adherence scoring), alerting and
   auto-generated report artefacts.

The tolerances (amount tolerance with a floor, date window in business days,
maximum statement age) live only in the operator's `risk-policy.toml` under
`[recon]`. Fetch retry and backoff are code constants.

2026-07-18, risk-policy v3: statement-confirmed flows are the authoritative
`cumFlows` input and matched declarations are a provisional bridge for the
fetch lag. A clean, fresh report whose equity check is inside
`recon.max_equity_divergence_pct` extends the reconcile clock automatically,
journaled as origin `daemon-auto` with the report id. A statement flow with no
declaration is the non-exception category `confirmed`.

Owner, 2026-10-22 13:56 CEST: compare equity on the same valuation and FX
basis, retain the evidence, and keep policy limits unchanged.

Accepted residual risk (operator, 2026-07-13): a standing broker-history
credential exists on disk; a parser gap on a real statement can stall
reconciliation until fixed; the daily fetch adds a network dependency whose
failure shows as staleness.

## Fetching

The first automatic attempt is at 06:30 Europe/Berlin, with a retry every 30
minutes after a temporary failure. The target is the latest completed US
equity session. The report's own `toDate` is the coverage truth; the scheduler
never invents one. Edge shares the credential and request lane.

## Reconciliation

- Statement deposits, withdrawals and transfers are matched to declared events
  on type, amount within tolerance and value date within the window.
- Categories: `matched`, `confirmed`, `ledger_only`, `amount_mismatch`,
  `date_mismatch`, `uncategorized`. Under risk-policy v2 an undeclared flow is
  the exception `missing_from_ledger`.
- Dividends, withholding, interest, fees and corporate actions are excluded
  from flow matching by type. Declaring a loss as a withdrawal therefore
  surfaces as `ledger_only`.
- Resolutions are journaled: declare, counter-declare, or dismiss with a
  reason.
- `recon.status` names why a clean report did not extend the clock, without an
  amount or threshold. A statement past `recon.max_report_age_days` reads
  `report_stale`; a report not yet judged reads `evaluation_pending`. A
  report is judged again after a policy revision or a dismissal.

### Comparable equity evidence

For the latest statement day the runtime NLV sample is revalued at the
statement's closing marks and FX, and the unchanged divergence limit applies
to that normalised difference. Statement balances never replace runtime
balances, and display-repaired FX never enters the evidence. The bridge
supports stocks and options. A missing rate, an unsupported instrument, a
changed inventory or a sample without retained basis gives an unverified
comparison and extends no clock.

## Rollback

Reverting the phase 3a code leaves the retained statements and recon store
inert. The report requirement retires only by a policy revision. Neither
changes a trading path.
