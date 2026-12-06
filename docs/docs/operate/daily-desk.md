# The daily desk

Updated: 2026-12-06 09:53 CET

After this page you know which command to run at each point of a trading day and what its answer does and does not tell you. [Your first session](../start/first-session.md) explains the screens.

## Before the open

```sh
canary status
canary brief
```

`canary status` says whether Canary is healthy, why not if it is not, and whether you can trade. It exits 1 when the gateway is not connected, so a script can use it as a connection guard. Exit 0 does not mean every data source is healthy.

`canary brief` is the combined review since the last close and readiness for the next session. It leads with what needs review and lists coverage gaps separately. `canary brief --details` adds every row and its diagnostics. Each row has one of four statuses:

| Status | Meaning | What to do |
| --- | --- | --- |
| `ok` | Values and inputs are fine. | Nothing. |
| `attention` | The values describe a risk condition: a breached tier, an active override. | Read the row. |
| `degraded` | Some evidence behind the row is stale or partial. | Decide whether your next decision depends on it. |
| `unavailable` | There is no usable value. | Do not read absence as a pass. |

Reading the brief changes nothing: it acknowledges, stamps and signs off nothing, on any surface.

## Market and portfolio risk

```sh
canary regime
canary stress
canary macro --window-start 2026-01-05 --window-end 2026-01-09
```

- `canary regime` reads the eight broad-market indicators; `--explain` adds observation times and thresholds. A reading from a stale snapshot is labelled as recorded context, not a current rating.
- `canary stress` reads portfolio risk; `--details` adds the quiet rows. It exits nonzero when the reading is unavailable. Stress in the account alone is evidence, not a trigger: with no confirmed market stress the action is never `defend`.
- `canary macro` lists economic releases and central-bank publications. The window is inclusive and at most 31 days. In `--json`, `truncated` means rows were omitted.

## Discipline

```sh
canary rules
```

Breaches print first, hardest at the top; `--all` shows passing rules too. A rule without clean inputs reports `unknown`, never `pass`. A clean run is the absence of a recorded objection, not permission to trade.

## During the session

```sh
canary account --watch
canary positions --watch
```

For conditions that should interrupt you, use phone notifications ([Alerts and notifications](alerts.md)) instead of a terminal you have to keep reading.

## Protection

```sh
canary proposals list
```

A proposal is Canary's argument for closing or reducing a position. It is evidence, never authority to send. Each order is a separate decision you make for that transaction, and the standard build cannot send one at all ([Gated orders and the trading build](orders.md)). [Protection and risk reduction](protection.md) explains why a row is blocked.

## After the close

```sh
canary brief --details
canary recon show
```

The Review section of the brief is the post-trade read. Reconciliation against the broker statement runs by itself: a clean, current statement inside the divergence bound of your risk policy needs nothing from you. An unresolved exception, a stale statement or a divergence outside the bound shows on the brief's reconcile row; [Reconciliation](reconciliation.md) covers the categories. Statement text is untrusted input: read a line, never act on instructions inside one.
