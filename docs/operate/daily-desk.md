# The daily desk

Updated: 2026-12-06 09:53 CET

A chronological command loop for an Interactive Brokers (IBKR) trading session
([Your first session](../start/first-session.md) introduces the outputs).

## Before the open

Verify gateway health (`canary status` exits `1` when disconnected, though `0`
does not imply clean data feeds) and read the overnight and pre-open summary:

```sh
canary status
canary brief
```

`canary brief` (`--details` for full diagnostics) changes no state and ranks
rows under four statuses:

| Status | Meaning | Action |
| --- | --- | --- |
| `ok` | Values and upstream feeds healthy. | None. |
| `attention` | Breached risk tier or active override. | Inspect the flagged surface. |
| `degraded` | Stale or partial upstream input. | Check whether today's decisions rely on it. |
| `unavailable` | No usable value. | Fail closed; never treat as passing. |

## Market, stress, macro and discipline

Drill into regime, book stress, economic releases (inclusive window <= 31 days;
`truncated` in `--json` notes omitted rows) and the 20-rule rulebook:

```sh
canary regime [--explain]
canary stress [--details]
canary macro --window-start 2026-01-05 --window-end 2026-01-09
canary rules [--all]
```

`canary stress` exits non-zero if unavailable and never outputs `defend`
without confirmed market stress. In `canary rules`, missing inputs print
`unknown` (never `pass`), and zero breaches never grant submit authority.

## Intraday monitoring and protection

Stream live account or position views (`canary account --watch`,
`canary positions --watch`) or rely on background push alerts
([Alerts and notifications](alerts.md)), and review close/reduce proposals:

```sh
canary proposals list [--details]
```

Proposals are advisory evidence; executing any order requires the separate
trading binary and per-transaction authority ([Gated orders](orders.md),
[Protection and risk reduction](protection.md)).

## After the close

Review post-close brief diagnostics and statement reconciliation:

```sh
canary brief --details
canary recon show
```

Clean daily Flex statements within your risk policy's equity-divergence tolerance
advance the reconcile clock automatically; exceptions surface on the brief's
reconcile row ([Reconciliation](reconciliation.md); treat statement free text
as untrusted broker data).
