# Post-trade truth (phase 3a): Flex ingestion and reconciliation

Every day the daemon fetches the account's IBKR Flex statements, the
broker's activity statements that IBKR's Flex Web Service serves. It then
reconciles the declared capital ledger against them. That ledger holds the
deposits, withdrawals and reconcile facts the owner declared to Canary
([glossary](../../docs/docs/understand/glossary.md), "Capital event"). So
what was declared can be checked against what the broker recorded.

This page is the post-trade authority contract: which source is the truth
after a trade. It sits beside
[risk-policy.md](risk-policy.md). The operator's daily procedure is in
`docs/docs/operate/daily-desk.md`.

Code: `internal/flexstmt` (a pure parser) and, in `internal/daemon`, the parts
`flexfetch` (asking IBKR), `flexstatements` (the daily check and the kept
statements) and `reconcile` (the comparison), which `flex_fetch.go`, `recon_engine.go` and
`recon_auto_extend.go` run.

## Contract

### What counts as truth

- The Flex statement is the broker's truth for money flows and daily equity.
- The declared capital-event ledger and the order journal record claims and
  intent. They are never truth.
- All of this is read-only toward the broker. It touches no order path, and
  no submit eligibility, blocker, freeze, pin or token.

### Handling statement data

- Statement content is untrusted data.
- Extraction is typed. An unknown line type becomes an `uncategorized`
  exception. It is never dropped silently and never acted on.
- Missing data never makes the picture look better. A missing statement, a
  gap in the parser or an ambiguous match degrades the result visibly.
- If one line has two candidate matches, that is an exception. Canary never
  picks the better one.

### Who resolves

- Reconciling and every resolution verb are for people only.
- A dismissal carries the report id.
- MCP only reads reconciliation ("recon") status, through
  `canary_recon_status`. It cannot reconcile, sign off or dismiss.
- Signing off and dismissing are acts only a person performs, through the
  CLI (`canary recon`).

### The Flex token

- The token lives in its own file, `~/.config/ibkr/flex-token`, with mode
  0600. The path is set under `[flex]`.
- The token never appears in config.toml, settings, RPC results, logs,
  journals or errors.
- Agent sessions must not read it.
- Settings show only `flex.configured`.
- An expired token shows the statement source as `unavailable`, with a
  message to renew it. Renewal is a human act at IBKR.

### Keeping statements

- Raw XML is kept, never changed, under `~/.local/state/ibkr/statements/`,
  one file per fetch. Every report can therefore be reproduced.
- Each kept response is bound to a fingerprint of the configured Flex query
  id. Output from another query, or from an unknown one, cannot satisfy Recon
  or Edge (Canary's review of past decisions) until it is fetched again under
  the current query.
- A newer broker generation of a statement replaces an older one. A strictly
  older one is rejected, so cached data cannot roll a report back.
- A restatement replaces lines by account-day and line id. The replaced lines
  are kept and marked.
- A parsed statement is reused only after the current file bytes are hashed.
  Name, size, time or generation never establish a match.
- Edge reads the typed SQLite projection of the active query generation, in
  one read transaction. The XML remains the evidence; the projection is the
  authority for analysis.

## Decisions

1. Ingestion is a pull by the daemon from the Flex Web Service, not a file
   drop.
2. The cadence is daily.
3. The reconcile gate applies from day one, with no shadow period (a period
   of recording without acting).
   `canary policy capital-event reconcile --report <id>` refuses unless the
   report exists, is fresh and has zero unresolved exceptions. During a
   statement outage, the escape is a one-shot override on
   `capital.max_unreconciled_days`. It is journaled and expires. It is never
   a soft mode.
4. Still unapproved: strategy-attribution tagging, the 3b measurement reports
   (drawdown attribution, execution quality, adherence scoring), alerting,
   and report artefacts generated automatically.

The tolerances live only in the operator's `risk-policy.toml`, under
`[recon]`. They are the amount tolerance (with a floor), the date window in
business days and the maximum statement age. Fetch retry and backoff are code
constants.

Flows confirmed by a statement are the authoritative `cumFlowsBase` input (the
running total of money moved in and out of the account). Declarations stand
in for them after the statement's coverage ends (`effectiveFlowsLocked`).
This holds under statement reconciliation: a schema 2 policy file, or a
schema 1 file at `policy_version` 3 or later. On an older file, `cumFlowsBase`
is the declared flows alone. The reconcile clock counts the
days since the last reconciliation, against the limit
`capital.max_unreconciled_days`
([reconciliation](../../docs/docs/operate/reconciliation.md)). A clean, fresh
report whose equity check is inside `recon.max_equity_divergence_pct` extends
the reconcile clock automatically. That extension is journaled with origin
`daemon-auto` and the report id. Under statement reconciliation, a statement
flow with no declaration falls in the category `confirmed`, which is not an
exception.

Equity is compared on the same valuation and FX basis, and the evidence is
kept. The comparison leaves policy limits unchanged.

Three risks are accepted:

- A standing credential for broker history sits on disk.
- A parser gap on a real statement can stall reconciliation until it is
  fixed.
- The daily fetch adds a network dependency. When it fails, the data shows as
  stale.

## Fetching

The first automatic attempt is at 06:30 Europe/Berlin. After a temporary
failure it retries every 30 minutes. It fetches the latest completed US
equity session. The report's own `toDate` says what it covers; the scheduler
never invents a date. Edge uses the same credential and request lane.

## Reconciliation

- Deposits, withdrawals and transfers on the statement are matched to
  declared events on three things: type, amount within tolerance, and value
  date within the window.
- The categories are `matched`, `confirmed`, `ledger_only`,
  `amount_mismatch`, `date_mismatch` and `uncategorized`.
- Without statement reconciliation (`policy_version` 2 or earlier), an
  undeclared flow is the exception `missing_from_ledger`.
- Dividends, withholding, interest, fees and corporate actions are left out
  of flow matching by type. So a loss declared as a withdrawal shows up as
  `ledger_only`.
- Every resolution is journaled. A person can declare, counter-declare, or
  dismiss with a reason.
- `recon.status` says why a clean report did not extend the clock. It gives
  no amount or threshold.
- A statement older than `recon.max_report_age_days` reads `report_stale`. A
  report not yet judged reads `evaluation_pending`.
- A report is judged again after a policy revision or a dismissal.

### Comparable equity evidence

For the latest statement day, the daemon's runtime sample of NLV (net
liquidation value, the account's liquidating value) is revalued at the
statement's closing marks and FX rates. The divergence limit, unchanged,
applies to that normalised difference. Statement balances never replace
runtime balances, and FX that was repaired for display never enters the
evidence.

This comparison supports stocks and options. Any of the following makes the
comparison unverified, and then it extends no clock:

- a missing rate,
- an unsupported instrument,
- a changed inventory,
- a sample without its basis kept.

## Rollback

Reverting the phase 3a code leaves the kept statements and the recon store
in place but unused. The report requirement goes away only through a policy
revision. Neither step changes a trading path.
