# Sensors

Updated: 2026-12-20 10:33 CET

How Canary establishes freshness, provenance and fail-closed health across
market and portfolio measurements ([Concepts](concepts.md) defines what each
number measures). Only `canary daemon` polls sources and computes verdicts; the
CLI, Model Context Protocol (MCP) server and paired app render those stored
snapshots without refetching, and no sensor output grants submit authority or
proves alert delivery.

## Dependencies and boundaries

[![How observed sources become daemon-owned sensors, dependent decisions, and downstream alerts](../../site/diagrams/sensor-authority-pipeline.svg)](../../site/diagrams/sensor-authority-pipeline.svg)

Gamma feeds Regime, and Regime plus market events feed Stress and the Rulebook;
downstream consumers inherit the exact published upstream snapshot and health
rather than recomputing it. By contrast, the mandate's regime gate and
[`canary strategy-one`](../reference/cli.md#canary-strategy-one) read settled
daily bars and breadth history directly without reading the Regime stage.

## Read the state before the number

[![Freshness timeline from proactive refresh through expiry, not-due carry, and a fail-closed gap](../../site/diagrams/sensor-freshness-timeline.svg)](../../site/diagrams/sensor-freshness-timeline.svg)

Successful refreshes atomically replace a sensor's `last-good` snapshot; failed
refreshes keep the prior reading at its original `as_of` timestamp with an
explicit degraded health code (never stamping a new clock or defaulting missing
values to `0`). Freshness surfaces across `source_health[].status`,
`source_health[].refresh_state`, Regime `freshness.class` and `status`, and
breadth `state`:

| State | Meaning | Operational rule |
|---|---|---|
| `ok`, `current`, `fresh`, `ready` | Complete, in-window observation. | Usable; only `fresh` rows can earn new Regime red confirmation. |
| `not_due` | Venue or publisher window closed; no newer print can exist. | Last reading stands and retains prior confirmation (cannot earn new confirmation; failed due fetches are `stale`, never `not_due`). |
| `pending` | Scheduled refresh in flight within its grace window. | Prior value is context only; turns `overdue` once grace expires. |
| `partial` | Subset of fields, symbols or sources arrived. | Unreceived portions remain unknown. |
| `stale` | Exceeded freshness window or failed a due refresh. | Historical context only; dependent gates degrade or hold. |
| `overdue` | Expected newer observation did not arrive. | Data defect, not a calm reading. |
| `fetch_failed`, `fetch_failed_backoff` | Last fetch failed (`_backoff` awaits `next_attempt`). | Inspect `last_failure` and `next_attempt`; do not poll tighter. |
| `unknown`, `unavailable`, `error` | Unestablished or unusable input. | Fail-closed: never treated as healthy, inactive or passing. |
| `degraded` | Result served with source or model-fit caveats. | Read the named blocker. |
| `computing`, `cold` | Background job running or not yet started. | Wait; progress is not a measurement. |

## Gamma

Read via `canary regime --json [--profiles]`, `canary brief --json` and
`canary status --json` (there is no standalone gamma command):

- Only `quality.rankability: "rankable"` rows vote in Regime or confirm stress
  (`context_only`, `blocked` and `unavailable` do not vote; missing `0DTE` is
  disclosed without blocking a healthy `SPX` read, and method-version changes
  invalidate cached results).
- Refreshes every 15 minutes during regular US options hours (`09:30-16:15` New
  York), remaining `rankable` up to 60 minutes in session and 24 hours post-close.
  Between sessions it holds `not_due`, turning `pending` for 30 minutes at the
  options open (where prior-session results cannot vote) and `overdue` if
  unfinished after 30 minutes.

## Regime

Eight rows map into six clusters (`Volatility`: `VIX/VIX3M`, `VVIX`; `Credit`:
`HYG/SPY`, cash OAS; `Funding`: CP minus T-bill; `FX`: `USD/JPY`; `Gamma`:
`SPX`/`SPY`; `Breadth`: S&P 500), refreshed every 5 minutes (~1 minute before
expiry) and read via `canary regime [--explain] [--json]`:

- Confirmation: red rows confirm only while `fresh`, deep/persistent enough,
  and within cluster age bounds (3-7 days), retaining confirmation while
  `not_due` and dropping it on `pending`/`stale`/`overdue`. Volatility, funding
  and cash credit are witnesses (all three confirmed red trigger `act` and push
  alerts even on a flat tape); `HYG/SPY`, `USD/JPY`, gamma and breadth only
  co-sign a standing witness.
- Missing evidence: one impaired cluster lowers readiness; two impaired
  clusters, an unattributed defect, or loss of the witness supporting a
  confirmed stage blanks the stage to `data_quality` (holding any confirmed
  stress latch). An unreadable witness alongside a yellow/red co-sign forces
  `early_warning` rather than calm.
- Cadence specifics: `VVIX` holds `not_due` until `09:30` New York after the
  next session. `VIX/VIX3M` carries the prior `VIX3M` close for 5 minutes from
  `09:31`, cross-checks Cboe's daily close off-hours (`overdue` on mismatch),
  and carries a missed live `VIX3M` poll up to 15 minutes only while `VIX`
  moves `< 1%` (since frozen Interactive Brokers (IBKR) quotes repeat old ticks
  on demand). Breadth starts 35 minutes post-close (`pending` 90m, checkpointed
  every 120 names). `USD/JPY` is `not_due` on weekends and `17:00-17:15` New
  York.

## Stress and Rulebook

Evaluated every minute by the daemon:

- Stress (`canary stress --details`) consumes account, positions, published
  Regime, held-name market events, and current Rulebook output. Account and
  positions go stale after 10 minutes before/during the US session (90 minutes
  outside it; daily P&L is required in session and `not_due` outside). Reg SHO
  and halt feeds are required for any held book, and borrow feeds whenever a
  short stock is held; any missing/stale required input returns
  `confirm_inputs`. Account fields carry explicit availability flags (`0` only
  when received) under a single-account `authority` block.
- Rulebook (`canary rules --all --json`; [The rulebook](rulebook.md)) caches
  per-account/session snapshots up to 75 seconds. Missing or conflicting inputs
  yield `unknown` (never `pass`), stale Regime stages evaluate against the
  stricter of carried and calm thresholds, and earnings dates stay fresh for 24h
  (retained 45d, retried after 15m, falling back to SEC expected windows:
  [Expected earnings dates](rulebook.md#expected-earnings-dates)).

## Market events

| Source | Flag | Freshness contract |
|---|---|---|
| Nasdaq Reg SHO file | `reg_sho_threshold` | Polled every 12h; valid up to 96h (Nasdaq list only). |
| Nasdaq trade halts | `luld_pause`, `halt_regulatory_or_news` | 1 minute (absence inconclusive without current feed). |
| IBKR shortable shares (tick 236) | `borrow_inventory_tight` | 2 minutes within session; absent symbols retried after 30m. |
| IBKR short-stock FTP file | `borrow_fee_extreme` | US equity hours: fresh 15m, usable 90m, `not_due` off-hours (`>N` is lower bound; `NA` is unknown, never `0`). |
| Trader Workstation (TWS) `FEE_RATE` history | none | Fallback context on held shorts (`scale_status=unverified`, `policy_eligible=false`; never sets/clears flags). |

Books with no short stock mark borrow sources `applicability: not_relevant`
(valid up to 15m on non-current streams until book/account changes).

## Data health and operator checklist

`canary data health` (`data.health` v1, <= 30 KiB per page, 7-day / 128-transition
history per source with explicit restart gaps) reports `state` (`current`,
`limited`, `unavailable`, `unverified`) plus `availability`, `data_type`,
`cadence_state` (`not_due`, `pending`, `overdue`), `applicability`, `cause`
(`upstream_publication_pending` on `regime:vix_term` / `regime:vvix`), and
`usability` (gamma). `last_success` advances only on real upstream receipts;
front-future contract IDs expire after 6h or UTC midnight; NY Fed macro dates
never mask a failed BLS feed; and failed gamma runs stay unusable until the
next regular-session calculation replaces them.

Triage sequence: check `canary status --json`, inspect `source_health`, `as_of`
and freshness on the owning surface (`Gamma -> Regime -> Stress`), and respect
`not_due` or `next_attempt` windows rather than polling manually.
