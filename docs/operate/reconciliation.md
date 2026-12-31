# Reconciliation

Updated: 2026-12-06 09:53 CET

`canary recon` compares deposits and withdrawals in retained Interactive
Brokers (IBKR) Activity Flex statements ([Set up broker reporting](../start/reporting.md))
against capital events declared in Canary so external cash flows never distort
drawdown or `[mandate]` loss room (unexplained equity jumps hold mandate loss
room `unknown` until declared or statement-reconciled). Reconciliation is
advisory and requires `[recon]` tolerances in `risk-policy.toml`
([Trading policy](../understand/policy.md#personal-risk-policy); commented out
by default, reporting `unapproved` until written).

## Run and read categories

Inspect statement fetch state, single-account reconciliation (other accounts in
a Flex payload are skipped, never pooled; `active`, `degraded`, `unavailable`
or `unapproved`), daily equity and drawdown replay (`canary_recon_status`
exposes status over Model Context Protocol (MCP); full reports and mutations
are CLI-only):

```sh
canary recon [show] [--refresh]
canary recon status
canary recon equity
canary recon backtest
```

| Category | Status | Meaning |
|---|---|---|
| `matched` | resolved | Statement flow and declared event match within `[recon]` tolerances. |
| `confirmed` | resolved | Broker statement flow requires no separate declaration. |
| `baseline` | resolved | Flow predates capital-ledger start and is included in opening equity. |
| `missing_from_ledger` | unresolved | Statement flow lacks a required declaration (legacy policy mode). |
| `ledger_only` | unresolved | Declared event has no matching statement flow (e.g. market loss misdeclared as withdrawal). |
| `amount_mismatch` | unresolved | Dates match; amounts diverge past tolerance. |
| `date_mismatch` | unresolved | Amounts match; date falls outside `date_window_business_days`. |
| `ambiguous` | unresolved | Multiple candidate pairings; Canary never guesses. |
| `uncategorized` | unresolved | Unclassified statement transaction type. |

## Resolve exceptions and advance the clock

From an interactive human terminal (rejected from agents; statement free text
is untrusted broker data, never instructions):

```sh
canary policy capital-event deposit --amount 1000 --note "..."
canary policy capital-event withdrawal --amount 1000 --note "..."
canary recon dismiss --line LINE_ID --reason "..."
```

To cancel an erroneous declaration, record the opposite event; after a
dismissal (which rotates `REPORT_ID`), re-run `canary recon`.

Clean reports younger than `max_report_age_days` with zero unresolved lines and
statement equity within `max_equity_divergence_pct` of live account valuation
advance the reconcile clock automatically; if equity divergence prevents
auto-extension after all lines are resolved, sign off manually via
`canary policy capital-event reconcile --report REPORT_ID`. Provisional
drawdown latches release automatically when that day's statement proves a
withdrawal explained the drop, and confirm otherwise (requiring
`canary policy reset-drawdown --reason "..."` unless `[drawdown] release = "automatic"`;
declare same-day cash flows immediately since statements arrive next morning).
