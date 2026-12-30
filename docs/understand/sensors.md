# Sensors

Updated: 2026-12-20 10:33 CET

How to tell whether a reading is current, and what Canary does when it is
not. [Concepts](concepts.md) says what each measurement means.

The daemon is the only place a measurement is made. It fetches the sources,
keeps the last complete result and evaluates it; the CLI, MCP server and app
read that result and never refetch or recompute. A sensor result authorises
no order and does not prove that an alert reached a device.

## Dependencies and boundaries

[![How observed sources become daemon-owned sensors, dependent decisions, and downstream alerts](../../site/diagrams/sensor-authority-pipeline.svg)](../../site/diagrams/sensor-authority-pipeline.svg)

Gamma feeds Regime. Regime and market events feed Stress and the Rulebook. A
dependent sensor receives the upstream result with its health and does not
recompute it: Stress uses the exact published Regime result, and the Rulebook
uses its stage.

The mandate's regime gate and strategy one read daily closes and the breadth
history directly. Neither reads the Regime stage.

## Read the state before the number

[![Freshness timeline from proactive refresh through expiry, not-due carry, and a fail-closed gap](../../site/diagrams/sensor-freshness-timeline.svg)](../../site/diagrams/sensor-freshness-timeline.svg)

A successful refresh replaces the last-good result as a whole. A failed
refresh leaves the older result visible with its original time and an
explicit health state. An old value is never given a new timestamp, and a
missing value is never zero.

The state appears in five fields:

- `source_health[].status`: `ok`, `partial`, `stale`, `unknown`, `degraded`
- `source_health[].refresh_state`: `current`, `not_due`, `pending`,
  `fetch_failed`, `fetch_failed_backoff`
- `freshness.class` on a Regime row: `fresh`, `not_due`, `pending`, `stale`,
  `overdue`
- `status` on a Regime row: `ok`, `stale`, `computing`, `unavailable`, `error`
- `state` on the breadth result: `cold`, `computing`, `ready`, `degraded`

| State | Meaning | How to read the value |
|---|---|---|
| `ok`, `current`, `fresh`, `ready` | A complete, current observation. | Use it. `fresh` is the only state in which a red Regime row can earn confirmation. |
| `not_due` | The source's publication or trading window is closed, so no newer observation can exist. | The last reading stands. A red row that had confirmed keeps its confirmation; one that had not cannot gain it. |
| `pending` | A refresh for the current period is running, inside a bounded window. | The previous value is context only. It becomes `overdue` at the deadline. |
| `partial` | Some expected fields, symbols or sources arrived. | Use only the complete part; the rest is unknown. |
| `stale` | The value is older than its allowed window, or a due refresh failed. | Old context. Dependent decisions degrade or block. |
| `overdue` | A newer observation should already exist. | A data failure, not a warning signal. |
| `fetch_failed`, `fetch_failed_backoff` | The last fetch failed; with `_backoff` the retry is waiting. | Read `last_failure` and `next_attempt`. Do not force a refetch. |
| `unknown`, `unavailable`, `error` | The state cannot be established, or no usable value exists. | Never read as healthy, inactive or passing. |
| `degraded` | A result exists but its source or model quality limits its use. | Read the blocker. |
| `computing`, `cold` | A background calculation is running or has not started. | Wait. Progress is not a measurement. |

A failed refresh is `stale`, never `not_due`: the difference is whether a
newer observation could exist, not whether one arrived.

## Gamma

SPX and SPY results carry `quality.rankability`. Only `rankable` may set a
Regime band or confirm stress. `context_only` is shown and does not vote.
`blocked` and `unavailable` are not signals. Some of the quality bars behind
that gate are heuristic; the result names the gate and its reason.

Timing:

- A request with no result returns `computing` with an estimate. The compute
  takes minutes.
- During US options hours (09:30–16:15 New York) a result is due for refresh
  after 15 minutes. Last-good is served while the replacement computes.
  Outside those hours nothing refreshes.
- A result is rankable for at most 60 minutes during the session and for at
  most 24 hours as a closed-session result.
- In Regime, the last completed session's result is `not_due` until the next
  open. At the open it is `pending` for at most 30 minutes while the first
  compute runs, then `overdue`. A prior-session result does not rank during
  the session, so gamma confirms nothing between the open and that first
  compute.
- A result from an earlier version of the method is never served as current.
- A missing 0DTE horizon is disclosed and does not block an otherwise healthy
  SPX result.

There is no gamma command. Read it through `canary regime --json` (add
`--profiles` for the profile arrays), `canary brief --json` and
`canary status --json`.

## Regime

The eight rows group into six clusters.

| Cluster | Rows |
|---|---|
| Volatility | VIX/VIX3M term structure; VVIX |
| Credit | HYG/SPY divergence; high-yield and investment-grade spreads |
| Funding | Commercial-paper/T-bill spread |
| FX | USD/JPY weekly move |
| Gamma | SPX dealer gamma with SPY as context |
| Breadth | S&P 500 breadth |

**What confirms.** A red row confirms only while it is `fresh`, deep and
persistent enough, and no older than its cluster's age bound of three to
seven days. A confirmed row keeps its confirmation while `not_due` and loses
it when `pending`, `stale` or `overdue`. Volatility, funding and cash credit
spreads are witnesses and can open a warning; the HYG/SPY proxy, USD/JPY,
gamma and breadth count only beside a standing witness. A witness's
unconfirmed red can support `early_warning`. When all three witnesses are
confirmed red, the stage reads act and raises an alert, also on a flat
market.

**What missing evidence does.**

- One cluster with defective or old evidence lowers readiness and is named.
- Two such clusters, a defect that cannot be attributed, or a defect in the
  evidence the current stage rests on, give `data_quality` with the label
  `Market state undefined — data incomplete`.
- A witness that cannot be read while another row is yellow or red gives
  `early_warning`, never a calm stage: what cannot be read is assumed to be
  the worst. Confirmed stress never reads calmer under a broken witness: if the
  witness it rests on cannot be read, the stage is blanked to `data_quality`
  and the latch holds.
- A reading that is not published yet is not unreadable. VVIX holds its last
  close until 09:30 New York on the morning after the next session. The
  VIX/VIX3M row holds the prior VIX3M close for five minutes from 09:31.

**Timing.**

- The published result is valid for five minutes and is refreshed about one
  minute before it expires. Polling does not change the schedule.
- A row's `*_quality.as_of` is when the observation arrived. In frozen mode
  the gateway re-sends its last value on request, so arrival time cannot date
  a frozen quote, and a name that delivers only size ticks looks alive while
  its price is fixed. No rule reads that age.
- **VIX3M.** In session the broker's tick is the source. Outside Cboe's
  publication window the served value is Cboe's dated daily close, and the
  broker's reading is compared with it. The row is `not_due` only while that
  comparison agrees; a contradicted or uncorroborated broker reading is
  `overdue`. A poll missed while VIX3M is publishing is `stale`: the last
  print is carried for at most 15 minutes and only while VIX has moved less
  than 1%, because an old denominator overstates backwardation.
- **Breadth** starts 35 minutes after the US equity close. The previous
  result is `pending` for at most 90 minutes, then `overdue`. Progress is
  saved every 120 names and at an orderly stop, so a restart resumes; after a
  crash it reads up to 119 completed names again.
- **USD/JPY** needs a live tick only while its venue trades. The weekend and
  the daily 17:00–17:15 New York break are `not_due`.

```sh
canary status --json
canary regime --json
canary regime --explain
```

Read the authority health and `as_of`, then each cluster's `source_health`,
then row freshness and eligibility, then `governors`, which explain a
severity lower than the red rows suggest. A green row does not make the
result usable when another required cluster is overdue. There is no history
or forced-refresh command.

## Stress

The daemon evaluates Stress every minute from five inputs: account,
positions, the published Regime result, market events for held names, and
the Rulebook's current result.

- Account and positions older than 10 minutes are stale before and during
  the US session, and older than 90 minutes outside it.
- Daily P&L is required during the US equity session. Outside it, its absence
  is `not_due`.
- A missing, old, partial or failed required input gives `confirm_inputs`
  with blocked readiness. The input gap is the headline even when other
  evidence is current.
- Reg SHO and halt health are required for any held book. Borrow health is
  required only when the book holds a short stock.
- Account and positions results carry an `authority` block naming the one
  account, paper or live, and whether the result is current. Each account
  field has an availability flag, so `0` means zero only when the field was
  received. Several managed accounts are never added into one.

`market.unconfirmed_signals` names each red row that is context and not
market pressure. `canary stress --details` shows the market rows and source
health.

## Rulebook

The daemon evaluates the rules in [The rulebook](rulebook.md) every minute.

- Readers reuse a result for up to 75 seconds, bound to the account and the
  broker connection. After that a reader gets a fresh evaluation or an
  explicit unavailable result, never another account's.
- A missing or partial input cannot produce a pass. Disagreeing earnings
  sources stay `unknown`.
- A carried or stale Regime stage is evaluated against its own thresholds and
  the calm ones, and the worse verdict is kept. Old market state can tighten
  a rule and never relax it.
- Outside the US equity session the daily P&L rule is `not_evaluated`; the
  other rules still evaluate.
- Earnings dates are fresh for 24 hours, kept for up to 45 days, and retried
  15 minutes after a failed fetch. While a US name has no current date, its
  row can carry an expected window instead
  ([Expected earnings dates](rulebook.md#expected-earnings-dates)).
- An order preview may carry rule warnings from this result. A preview
  without a warning is not evidence that the input was healthy.

```sh
canary rules --all --json
```

Read `status` and every `input_health` row before counting passes.

## Market events

| Source | Flag | Freshness |
|---|---|---|
| Nasdaq Reg SHO file | `reg_sho_threshold` | Fetched every 12 hours; a file may be up to 96 hours old. Covers Nasdaq's list only. |
| Nasdaq trade halts | `luld_pause`, `halt_regulatory_or_news` | One minute. Without a current feed, no halt is not conclusive. |
| IBKR shortable shares (tick 236) | `borrow_inventory_tight` | Two minutes. A missing tick is unknown; an absent symbol is asked again after 30 minutes. |
| IBKR short-stock file | `borrow_fee_extreme` | Refreshed during the US equity session: fresh for 15 minutes, usable for 90. Off-hours it is `not_due`. `>N` availability is a lower bound and an `NA` fee is unpublished, never zero. |
| TWS `FEE_RATE` history | none | Context for held shorts when the file is unusable. Its scale is unverified, so it never sets or clears a flag. |

Empty `flags` is conclusive only when source health shows current, complete
coverage. For a book with no short stock, the borrow sources carry
`applicability: not_relevant`. `borrow_fee_coverage` separates the global
file from the held-short context and names `policy_eligible`.

```sh
canary brief --json
canary rules --symbol SYNTH --json
```

## Data health

`canary data health` (`data.health`, schema version 1) reports each source
and data product. `state` is `current`, `limited`, `unavailable` or
`unverified`; the other fields explain why, are optional, and a missing one
means an older Canary wrote the row, not that the source is healthy.

| Field | Meaning |
|---|---|
| `availability` | Whether the last fetch worked. A failed latest fetch can sit beside data kept from an earlier one. |
| `data_type` | Delivery mode. Delayed or frozen data alone is not an outage. |
| `cadence_state` | `not_due`, `pending` or `overdue`. Not due does not clear a failed acquisition. |
| `applicability` | `not_relevant` only when the current scope verifiably needs no evidence. |
| `cause` | `upstream_publication_pending`: the publisher has not released the observation yet, an expected delay. Set only for `regime:vix_term` and `regime:vvix`. |
| `usability` | Whether the figure is fit to use, as judged by the part of Canary that computes it; set for gamma. |

- A required row that is `limited` only for an expected cause counts as an
  expected delay, not a source concern. A `not_due` row counts as current.
- `last_success` moves only when data actually arrives from the source.
  Reading the page, a fetch that was not due, or a source marked not
  relevant never moves it.
- History keeps seven days and at most 128 transitions per source; pruning
  sets `history_truncated`. A restart adds an explicit gap and restores no
  availability, entitlement or session, so there is no uptime claim across
  gaps. A page is at most 30 KiB; a source that cannot fit returns an error
  and nothing is dropped silently.
- Front-future resolutions keep contract identities, never prices, for six
  hours capped at the next UTC date. A reconnect or failed refresh never
  returns an old identity as usable.
- Shortable-inventory ticks are reused for two minutes within one broker
  session, and a zero the broker reports stays zero. Only a read of exactly
  the held names records `events:*` health, so an explicit-symbol read
  cannot overwrite it. The borrow sources' `not_relevant` verdict answers
  for up to 15 minutes while the stream is not current; a new name, another
  account or a held short ends it at once.
- The New York Fed calendar is a dated partial backup and cannot repair a
  failed BLS source; Canary does not invent release dates or events to
  fill a gap.
- A gamma figure that failed its checks stays marked unusable until a
  newer calculation replaces it: the first successful one of the next
  regular options session does, even when it is itself marked unusable.

## Operator checklist

1. `canary status --json`: gateway, data farms, background tasks and
   data-quality warnings.
2. Open the result that owns the sensor. Read status, source health, scope,
   `as_of`, freshness and warnings before the numbers.
3. Follow the dependency: Gamma before Regime's gamma row, Regime before
   Stress.
4. Re-read after the stated retry or publication window. Do not poll a
   source that reports `not_due` or a future `next_attempt`.
5. Sensor health says nothing about push delivery or acknowledgement.

None of these commands places, changes, cancels or authorises an order.
