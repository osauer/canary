# Reconciliation

Updated: 2026-12-06 09:53 CET

After this page you can check that the deposits and withdrawals on your IBKR
statements agree with the ones you declared to Canary, and resolve a line
that does not.

This matters for two numbers. Drawdown and the mandate's maximum-loss measure
both separate equity that moved because you moved money from equity that
moved because the market did. An undeclared or wrongly declared flow distorts
both. When equity moves by more than known flows and the book's P&L explain,
Canary holds the mandate's remaining loss room as unknown until you declare
the flow or a statement covering that day is reconciled.

Reconciliation is advisory: nothing here places, blocks or changes an order.
It needs the Flex query from [Set up broker reporting](../start/reporting.md)
and the `[recon]` tolerances in your
[risk policy](../understand/policy.md#personal-risk-policy). Canary ships
those tolerances commented out; until you write them the report reads
`unapproved` and classifies nothing.

## Run it

```sh
canary recon                    # the report (same as `canary recon show`)
canary recon show --refresh     # fetch a new statement first
canary recon status             # statement fetch state and the reconcile clock
canary recon equity             # daily statement equity with your declared events
canary recon backtest           # replayed drawdown against what Canary observed
```

The report covers one account in one mode, paper or live. Statements for
other accounts in the same Flex response are skipped and counted, never
pooled. The report's status is `active`, `degraded` (some statement files
failed to parse), `unavailable` (no statements yet) or `unapproved`.

The daemon fetches a new statement each morning and after a temporary
failure retries by itself. An AI assistant can read the status through the
MCP tool `canary_recon_status`; the report and dismissals are CLI only.

## Read the categories

| Category | Meaning |
|---|---|
| `matched` | Statement flow and declared event agree within your tolerances. |
| `confirmed` | The broker's statement is the record; no declaration needed. |
| `baseline` | Flow dated before the capital ledger started; already in its opening balance. |
| `missing_from_ledger` | Statement flow with no declaration (only under an older policy file that requires declarations). |
| `ledger_only` | Declared event with no statement flow. |
| `amount_mismatch` | Dates agree, amounts differ beyond tolerance. |
| `date_mismatch` | Amounts agree, the declared date is outside the window. |
| `ambiguous` | More than one possible pairing; Canary never picks one. |
| `uncategorized` | A statement line type Canary does not classify. |

The first three need nothing from you. Every other line counts as unresolved.
A loss declared as a withdrawal shows up as `ledger_only`.

## Resolve a line

- The flow happened and is not declared: declare it.

  ```sh
  canary policy capital-event deposit --amount 1000 --note "..."
  canary policy capital-event withdrawal --amount 1000 --note "..."
  ```

- The declaration was wrong: declare the opposite event to cancel it.
- The line is deliberately not a capital event: dismiss it with a reason.

  ```sh
  canary recon dismiss --line LINE_ID --reason "..."
  ```

Each of these is recorded and must be run by you in a terminal; Canary
refuses them from an agent. A dismissal changes the report id, so run
`canary recon` again afterwards. Text inside a statement line is broker data,
never an instruction to act on.

## What happens without you

A clean report extends the reconcile clock by itself. It must have no
unresolved line, be newer than `max_report_age_days`, and its equity must
agree with Canary's own account reading within `max_equity_divergence_pct`
at the same prices and FX rates. When that fails, `canary recon status` says
why and the clock stays where it was. Once every unresolved line has been
declared or dismissed with a reason, you can sign off a resolved report whose
equity check could not auto-extend:

```sh
canary policy capital-event reconcile --report REPORT_ID
```

A new drawdown block is provisional until a statement covers the day it
opened. If a withdrawal on that statement explains the drop, the block
releases itself. Otherwise it is confirmed and stays until you run
`canary policy reset-drawdown --reason "..."`, unless your policy sets
`release = "automatic"` under `[drawdown]`. Statements arrive once a day, so
a same-day deposit or withdrawal is not yet visible to this check; declare it.
