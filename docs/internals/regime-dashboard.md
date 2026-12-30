# Regime dashboard contract

Updated: 2026-12-30 09:19 CET

The daemon's Regime engine reads broad-market stress as one of seven stages:
`quiet`, `early_warning`, `confirmed_stress`, `panic`, `stabilization`,
`opportunity` or `data_quality`. It answers one question: are several
independent indicators confirming each other, or is the market broadly calm?
It is an evidence balance, not a forecast or a recommendation. This page is
the specification the daemon's thresholds are built from; a change to a
threshold changes this page and the code together.

Stress, not Regime, owns account and portfolio action, and may consume this
read. `canary regime [--explain] [--json [--view full|monitor] [--profiles]]`
and the MCP tool `canary_regime` serve it. There is no regime history command
and no forced refresh.

## Output shape

Each row carries its value, a band (`green`, `yellow`, `red` or unranked), a
status (`ok`, `stale`, `computing`, `unavailable`, `error`), source, as-of and
the threshold set used. The envelope adds `lifecycle`, `source_health` per
cluster and a semantic `fingerprint`. Missing, stale and degraded data stays
visible: a quiet reading with a critical input missing is not a confirmed
calm.

`--profiles` adds the gamma curves. After a restart they can be missing until
the next refresh; `profiles_unavailable` then says why. No figure or band is
read from them.

## Rows, sources and bands

| Row (cluster, role) | Source | Green | Yellow | Red | Threshold set |
| --- | --- | --- | --- | --- | --- |
| VIX/VIX3M (`vol`, witness) | IBKR index data in session; Cboe's dated daily VIX3M close outside its publication window | < 0.92 | 0.92 to under 1.00 | >= 1.00 | `vix_term_structure_v1` |
| VVIX (`vol`, witness) | Cboe daily VVIX close | < 90, or at level but not rising | >= 90 and up 3% or more over 5 sessions | >= 120 | `vvix_daily_v3` |
| HYG/SPY (`credit`, co-sign) | IBKR quotes and daily bars for `HYG` and `SPY`; banded on settled closes | HYG close at or above its 50-day average | HYG close below its 50-day average | HYG close below its 50-day average and SPY close at or above 97% of its 52-week high | `hyg_spy_credit_proxy_v1` |
| HY OAS (`credit`, witness) | FRED `BAMLH0A0HYM2` (high yield; the band reads this series only) and `BAMLC0A0CM` (investment grade) | < 4.0 and 20-observation widening < 0.50 pp | 4.0 to under 5.5, or widening 0.50 to under 1.00 pp | >= 5.5, or widening >= 1.00 pp | `hy_ig_oas_v1` |
| CP minus T-bill (`funding`, witness) | Federal Reserve 90-day AA financial commercial paper `RIFSPPFAAD90_N.B`; US Treasury 13-week bill rate; stored under the legacy series keys `RIFSPPFAAD90NB` and `DTB3` | < 25 bp, or at level but not widening | >= 25 bp and up 10 bp or more over 5 publications | >= 75 bp | `funding_cp_tbill_v2` |
| USD/JPY weekly change (`fx`, co-sign) | IBKR `USD.JPY` on IDEALPRO: the live tick against the close seven trading days earlier | yen strengthens < 1% | yen strengthens 1% to under 2% | yen strengthens >= 2% | `usd_jpy_carry_proxy_v1` |
| Dealer gamma (`gamma`, co-sign) | IBKR `SPX`/`SPXW` option chains, with `SPY` options as context | modelled GEX at spot positive, and no zero-gamma crossing within 2% of spot | spot within 2% of the nearest crossing | modelled GEX at spot negative, and no crossing within 2% of spot | `dealer_gamma_v3` |
| S&P 500 breadth (`breadth`, co-sign) | Daemon compute from IBKR daily bars of the index members | > 55% of members above their 50-day average | 40% to 55% | < 40% | `spx_breadth_50dma_v1` |

Notes the table cannot carry:

- VVIX and funding yellow are transitions, not zones: the level alone is
  green. A missing five-period change holds yellow at level; it never softens
  the warning.
- HYG/SPY bands on settled closes only. Its 50-day average and the SPY
  52-week high must reach the last completed session; a live quote cannot
  freshen an outdated baseline.
- VVIX, HY OAS and the funding spread are read from their publishers' daily
  files. A publisher that refuses a read leaves the row on its last values.
  Canary then asks less often, from every 15 minutes up to every four hours,
  and `canary data health` names the refusal on the row; after a day without
  an answer it counts as a source concern.
- The funding spread pairs the latest commercial-paper publication with the
  latest bill rate on or before that date, at most three calendar days
  earlier. The five-publication change uses the same join.
- Combined dealer gamma takes the shared band when SPX and SPY agree. When
  they differ it is red if the red index carries at least half of the gross
  gamma, otherwise yellow. Gamma is banded only when
  `gamma_zero.envelope.result.quality.rankability` is `rankable`;
  `context_only`, `blocked` and `unavailable` results stay visible and
  unranked. A missing or throttled SPY does not downgrade a rankable SPX, and
  a missing 0DTE bucket alone does not either.
- Gamma model-quality gates judge each index on its own slice, never pooled.
  The median skew-fit R² is preferred at 0.75 for SPX and 0.70 for SPY and
  blocks ranking below 0.50; between the two it ranks and discloses.
- Breadth bands on its value alone. It needs 80% of members covered to
  publish.

## Clusters, witnesses and co-signs

The composite counts clusters, not rows, so one market theme cannot vote
twice. Inside a cluster the worst ranked row wins. Unavailable, computing and
error rows are unranked.

- A **stress witness** measures stress directly: VIX/VIX3M, VVIX, funding and
  HY OAS. Only a witness starts a warning. It is judged by its own row; an
  outage of the row beside it does not mute it.
- A **co-sign** strengthens a warning a witness started: HYG/SPY, USD/JPY,
  dealer gamma and breadth. A co-sign red stays visible on its row, but its
  cluster counts as yellow until a witness stands, and co-signs never confirm
  each other. Alone it changes neither stage, headline nor tone; the read says
  "Context, not a stress reading on its own".
- Each row serves its `role` (`witness`, `co_sign`) and, when red, `red`
  (`counts`, `waiting`, `context`) in `row_standings`.
- A current HY OAS that has widened 0.50 pp or more over 20 observations opens
  a warning as a witness. A yellow from the level alone opens nothing.

**A witness nobody can read.** When a witness row is failed, unavailable,
overdue or past its age bound and a co-sign is yellow or red, a stage that
would read calm reads `early_warning` instead, and not `data_quality`: what
cannot be read is assumed to be the worst, and unknown cash evidence never
softens a live warning. The warning
opener is `witness_unavailable`, a red co-sign is named "weak", and the
trading rulebook moves to its early-warning thresholds. While that warning is
open, an outage of a co-sign row does not count toward the two-cluster floor.
Two dark witness clusters, or a defect that belongs to no cluster, still read
`data_quality`.

A reading that is not due yet is not dark:

- VVIX holds its last close until a newer one is due, at 09:30 New York the
  morning after the next options session. That hour assumes Cboe's file
  carries the close by then; it is not measured.
- VIX/VIX3M holds the prior VIX3M close for five minutes from 09:31 New York.
- A VIX3M tick carried for up to 15 minutes while VIX stays within 1% is still
  a reading. It degrades readiness and opens no warning.

What still bounds the read: no impaired input moves a stress stage below
`confirmed_stress` when that stands, a stress stage that proves nothing reads
`data_quality` with the rulebook's last bucket held, and a panic on a current
SPY fall of 7% or more is never blanked. An outage never reads calmer than
the confirmation it hid, and there is no exception for VIX/VIX3M: when a
confirmed stress rests on that row and the row goes dark beside red
co-signs, the row keeps its last red and its earned confirmation as
`latched`, the stage reads `data_quality` (governor `stage_blanked`, reason
`outage_hides_confirmation`), and the rulebook keeps its confirmed
thresholds until the row returns. The dark-witness `early_warning` above
therefore applies only where no confirmation is hidden.

## How inputs report currency

Every input reports one class, per evidence unit. A cluster takes the worst
class of its rows.

| Class | Meaning | May confirm | Cost |
| --- | --- | --- | --- |
| `fresh` | Current under the row's own cadence. | yes | none |
| `not_due` | The publication window is closed; no newer observation can exist. | keeps a confirmation earned while fresh, cannot gain one | none |
| `pending` | This period's refresh is in flight inside a bounded window. | no | none |
| `stale` | Older than its window, or a due refresh failed, inside an explicit tolerance. | no | degrades readiness |
| `overdue` | A newer observation should exist; also missing or untyped evidence. | no | data-quality defect |

- The confirm check is an allowlist on `fresh`, so a class added later
  confirms nothing until it is decided.
- `not_due` and `pending` are bounded by the cluster's `max_age_seconds`: four
  days for `vol`, `fx` and `breadth`, seven for `credit` and `funding`, three
  for `gamma`. A dead feed therefore reaches `overdue`. A row past its bound
  is not a current rating: its `current` is false in the monitor view.
- Dealer gamma is `pending` for 30 minutes from the options open while the
  first compute runs, and `overdue` once the in-flight marker or the window
  ends. Breadth is `pending` for 90 minutes after the close.
- One defective cluster degrades readiness, caps confidence and is named in
  `lifecycle.governors[]`. The stage becomes `data_quality` when two clusters
  are affected, when the defect belongs to no cluster, or when it sits in the
  evidence the current stage rests on.
- A cluster's class is derived from its rows; code that uses a cluster
  checks the specific reading it needs. The VIX day-change arms need the
  VIX leg only; the term ratio, and with it the term-inversion tape co-sign,
  needs VIX3M too.
- A VVIX close on its dated `not_due` schedule is bounded by its next due
  time, not by `max_age_seconds`. So is a scheduled dealer gamma reading: it
  holds until 30 minutes after the next options session opens, when a newer
  one should exist, so a long weekend does not expire it. A reading that
  missed a session has no due time and is `overdue`.
- The blank floor of two (`RegimeCurrencyBlankFloor`,
  `internal/rpc/lifecycle.go`) counts impaired clusters as well as defective
  ones, the stricter reading. While a dark-witness warning is open only
  witness clusters count toward it.
- A gamma blocked on open interest, model source or coverage is a defect;
  only a cadence-only block is excused. While gamma is `pending` readiness
  stays `ready` with the pending row disclosed.
- The other fixed numbers are defined in code: gamma's 30-minute grace
  in `GammaPublicationWindow` (`internal/daemon/regimecore/cadence.go`), the VIX3M
  carry's 1% and 15 minutes in `vix3mCarryMaxVIXMovePct` and
  `vix3mCarryMaxAge` (`internal/daemon/regimecore/indicators.go`).

## Confirmation eligibility and severity governance

### Eligibility gates

A red may confirm stress only when it is deep, persistent and fresh.
Otherwise it is provisional: shown
on the row, listed in `lifecycle.unconfirmed`, never counted toward
`confirmed_stress` and never in `confirmed_by`. A witness's provisional red
drives `early_warning`; a co-sign's opens nothing and, with no witness
standing, is repeated in `lifecycle.suppressed` as context. In
`data_quality` every unconfirmed red is repeated there, witnesses included.

A red is eligible at once at the fast depth, or after the minimum number of
New York sessions at the minimum depth. Values live in `regimeGates`
(`internal/rpc/history_index.go`).

| Row | Minimum depth | Fast depth | Sessions | Leaves red |
| --- | --- | --- | --- | --- |
| VIX/VIX3M | ratio >= 1.00 | >= 1.05 | 2 | ratio < 0.98 |
| VVIX | >= 110 | >= 120, which every red meets | 2 | < 115 |
| HYG/SPY | HYG close 0.25% below its 50-day average | 1.0% below | 2 | HYG close at or above the average |
| HY OAS | the band | >= 6.5 | 1 | < 5.25 and widening < 0.85 pp |
| Funding | the band | >= 105 bp | 1 | < 65 bp |
| USD/JPY | the band | >= 7.0% | 1 | yen move < 1.5% |
| Dealer gamma | signed depth >= 0.5% | >= 4.5%, or a profile short across the whole modelled range | 1 | signed depth < -0.5% |
| Breadth | <= 38% | <= 30% | 2 | >= 45% |

- HY OAS, funding and USD/JPY have no minimum depth beyond the red band and
  need one session, so a fresh red on any of them is eligible at once. The
  table carries their fast depths, but no reading is decided by them today.
- The comparisons are inclusive: a reading exactly at a minimum or fast depth
  meets it.
- Gamma depth is the average of the two indexes' depths weighted by gross
  gamma, the same weighting as the band. Negative modelled GEX gives positive
  depth.
- Eligibility latches for the life of the red streak. Freshness is never
  latched: `pending`, `stale` or `overdue` drops eligibility at once
  (`data_refresh_pending`, `data_stale`, `data_overdue`). A `not_due` row
  keeps what it had earned.
- A session is banked only from fresh evidence. Streaks count New York trading
  days.
- When an outage hides a red that had confirmed, and counting it would read
  confirmed stress, the stage is `data_quality` (governor `stage_blanked`,
  reason `outage_hides_confirmation`), and the rulebook keeps its last bucket.
  If the stage this replaced belongs to a stricter bucket, the rulebook moves
  to that one. No stage was read, so it counts as carried, never as current:
  each rule applies the worse of that bucket's limits and the calm ones, and
  stock additions and plan entries wait. On a closed date the rulebook keeps
  its last bucket.
- USD/JPY is fresh on a live tick while IDEALPRO trades (Sunday 17:15 to
  Friday 17:00 New York, less the daily 17:00 to 17:15 pause) and `not_due`
  otherwise. Dealer gamma is fresh from a compute on the current New York
  trading date; before the next open a prior-date result is `not_due`, and
  from the open until the session's first compute it does not confirm.

### Two independent VIX3M sources

Outside market hours the broker re-sends its last index value with no trade
time, so a stale VIX3M looks like a quiet market. Cboe's dated daily close is
read independently. Outside the publication window it is the served VIX3M
whenever it covers the last completed session, and `vix3m_cross_check` records
the result:

| Verdict | Meaning | Class |
| --- | --- | --- |
| `agree` | Both describe the last completed window and match. | `not_due` |
| `official_only` | The broker gave no VIX3M; the official close is the leg. | `not_due` |
| `pending_publication` | Cboe has not published the last window yet; the broker leg stands in for one session. | `not_due` |
| `disagree` | Both describe the same window and differ beyond the tolerance. | `overdue` |
| `unverified` | No usable official close within one session. | `overdue` |

Only a vouched leg may read `not_due`. The row serves `vix3m_source`,
`vix3m_official`, `vix3m_official_date` and, on a disagreement,
`vix3m_gateway_last`. Warnings: `vix3m_source_disagreement`;
`vix3m_official_close_pending` when Cboe's file was read but ends more than
one session back; `vix3m_official_close_unavailable` when no usable file was
read; `vvix_official_close_pending` when a due VVIX close was not read. In
session the broker is the source and the check does not run.

### Severity governance

Applied after stage selection and disclosed in `lifecycle.governors[]`:

1. While a confirming cluster's threshold set carries `pending_backtest`,
   evidence without a fresh tape co-sign (SPY down 1.5% or more, VIX up 10% or
   more, or a same-session term inversion) reads one severity rung down:
   `confirmed_stress` becomes watch.
2. If a confirming cluster's source health is stale, partial or degraded,
   severity caps at watch. An unrelated dead feed does not mute a fresh
   confirmation. A cluster holding its confirmation through its own `not_due`
   window caps severity only when fewer than two current clusters confirm.
   A panic on a current SPY print is exempt from both caps.
3. When equity volatility, funding and cash credit are all eligible red and
   standing, a confirmed stress reads act and sends a push alert, also on a
   flat market and without a tape co-sign.
   Co-signs do not count toward the three.

Display tone follows the governed severity, not the stage.

### Closed-date tape gating

"Tape" means the day's SPY and VIX moves. On an official non-trading date the
frozen last-session prints cannot enter or hold a tape-driven stage, cannot
co-sign, and cannot claim the panic exemption. Cluster reds still warn and
confirm on any date. The daemon stamps `tape_session_state` on each snapshot.
The rulebook's stage latch skips closed-date snapshots, so the last trading
day's stage governs the weekend.

On those dates the day-change fields are computed from the official closes of
the last two completed sessions and `spy_change_basis` and `vix_change_basis`
name the span. When the closes cannot be resolved the fields are withheld, not
backfilled.

## Composite logic

Stages are tested in this order; the first match wins.

| Stage | Trigger |
| --- | --- |
| `data_quality` | Fewer than three ranked clusters, or the currency rules above. |
| `panic` | SPY down 4% or more with at least one eligible red; or SPY down 7% or more. The print must be dated today. |
| `confirmed_stress` | Two or more eligible red clusters; or one eligible red with SPY down 2.5% or more or VIX up 20% or more; or SPY down 4% or more with at least two clusters yellow or worse. |
| `early_warning` | An eligible red cluster; a witness red that is provisional or not standing; HY OAS widening of 0.50 pp or more; three or more clusters yellow or worse, at least one of them a witness at yellow; a witness nobody can read beside a co-sign at yellow or red; or SPY down 1.5% or more, or VIX up 10% or more. |
| `opportunity` | No red, at most one yellow cluster, at least three ranked, SPY up 1.5% or more and VIX down 10% or more. Context only, never a trade instruction. |
| `stabilization` | No red, one or two witnesses at yellow, and SPY up 1% or more or VIX down 10% or more. |
| `quiet` | None of the above. |

The tape can confirm stress while every red is a co-sign; `confirmed_by` then
names `tape`.

The headline comes from one table (`regime.Headline`) that every surface
renders. The first matching row wins.

| Condition | Headline |
| --- | --- |
| stage `data_quality` | Market state undefined — data incomplete |
| no ranked cluster | No usable signal yet |
| fewer than 3 ranked clusters | Insufficient signal — too few inputs ready |
| every cluster ranked and eligible red | Full risk-off conditions |
| 3 or more eligible red | Broad stress regime |
| stage `confirmed_stress` or `panic` | Confirmed stress regime |
| stage `quiet`, `opportunity` or `stabilization` | Normal regime |
| at least one red cluster | Stress signal present |
| one witness warning without confirming | Watch: one unconfirmed stress signal |
| more than one | Watch: unconfirmed stress signals |
| 3 or more yellow | Elevated stress watch |
| anything else | Normal regime |

`cluster_eligible_red_count` counts red clusters that may confirm.
`cluster_provisional_red_count` counts witnesses that warn without confirming.
The stress read serves the same split in `market.unconfirmed_signals`.

## Method notes

- The gamma compute defaults to the six nearest expiries, strikes within 10%
  of spot capped at the nearest 80 per expiry, and a spot sweep of 15% either
  side. A replay must use the same selection.
- The gamma quality bars are heuristics; no ranked calibration corpus exists
  for them.
- Missing open interest is unknown, never zero. A priced leg without observed
  open interest may fit the volatility surface but is left out of OI-weighted
  GEX and disclosed in `warning_details`.
- The gamma sign is modelled under the calls-positive, puts-negative
  assumption. It is not observed dealer inventory.
- Rates volatility (MOVE) is outside the read until a verified IBKR contract
  or a licensed source exists. Do not proxy it with ETFs or futures.

## Decision events and calibration

Every decision-relevant snapshot appends one typed event to `daemon.db`: raw
values, bands, depths, streaks, freshness, eligibility, cluster tallies, the
lifecycle decision and governors. Events dedupe on the semantic fingerprint
with an hourly heartbeat. Each carries `currency_policy`
(`regime-currency-v1` from 2026-07-31, `regime-currency-v2` since a gamma
reading is bounded by its due time); a replay partitions on it and never
blends days from either side of a change. Events without the field predate
2026-07-31. `RegimeCurrencyPolicyVersion` (`internal/rpc/history_index.go`)
is bumped on every change to how a class is assigned or consumed; at startup
a stored decision line from another policy or line version is bound by
publication identity, not compared byte for byte, so an upgrade still starts.
`canary settings set regime.journal.enabled=false`
turns collection off.

The band and gate thresholds are heuristics. A threshold set drops
`pending_backtest` only with months of coverage, measured false-alarm and
recall rates against labelled episodes, regression tests for the new values,
and a new version label recorded on this page.
