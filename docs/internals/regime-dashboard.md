# Regime dashboard contract

Updated: 2026-12-30 09:19 CET

Specification for the daemon's broad-market Regime classifier (`quiet`,
`early_warning`, `confirmed_stress`, `panic`, `stabilization`, `opportunity`,
`data_quality`), served via `canary regime [--explain] [--json [--view full|monitor] [--profiles]]`
and `canary_regime` (threshold changes update this specification and code
together; Stress, not Regime, owns portfolio action).

Each row emits value, band (`green`, `yellow`, `red` or unranked), status
(`ok`, `stale`, `computing`, `unavailable`, `error`), source, `as_of` and
threshold set, wrapped in `lifecycle`, per-cluster `source_health` and a
semantic `fingerprint` (`--profiles` adds non-voting gamma curves, reporting
`profiles_unavailable` immediately after restart until refreshed).

## Rows, sources and bands

| Row (cluster, role) | Source | Green | Yellow | Red | Threshold set |
| --- | --- | --- | --- | --- | --- |
| `VIX/VIX3M` (`vol`, witness) | Interactive Brokers (IBKR) index ticks in session; Cboe dated daily `VIX3M` close off-hours | `< 0.92` | `0.92` to `< 1.00` | `>= 1.00` | `vix_term_structure_v1` |
| `VVIX` (`vol`, witness) | Cboe daily `VVIX` close | `< 90`, or `>= 90` not rising | `>= 90` and 5-session rise `>= 3%` (or 5-period delta missing) | `>= 120` | `vvix_daily_v3` |
| `HYG/SPY` (`credit`, co-sign) | IBKR settled daily closes for `HYG` and `SPY` | `HYG >= 50d SMA` | `HYG < 50d SMA` | `HYG < 50d SMA` and `SPY >= 97%` of 52w high | `hyg_spy_credit_proxy_v1` |
| `HY OAS` (`credit`, witness) | FRED `BAMLH0A0HYM2` (banded; `BAMLC0A0CM` IG context) | `< 4.0` and 20-obs widening `< 0.50 pp` | `4.0` to `< 5.5`, or widening `0.50` to `< 1.00 pp` | `>= 5.5`, or widening `>= 1.00 pp` | `hy_ig_oas_v1` |
| `CP minus T-bill` (`funding`, witness) | Fed 90d AA financial CP (`RIFSPPFAAD90_N.B`, key `RIFSPPFAAD90NB`) minus US Treasury 13w bill (`DTB3`, <= 3 calendar days prior) | `< 25 bp`, or `>= 25 bp` not widening | `>= 25 bp` and 5-pub rise `>= 10 bp` (or 5-pub delta missing) | `>= 75 bp` | `funding_cp_tbill_v2` |
| `USD/JPY` (`fx`, co-sign) | IBKR `USD.JPY` live IDEALPRO tick vs close 7 trading days prior | yen rise `< 1%` | yen rise `1%` to `< 2%` | yen rise `>= 2%` | `usd_jpy_carry_proxy_v1` |
| `Dealer gamma` (`gamma`, co-sign) | IBKR `SPX`/`SPXW` chains (`SPY` context), `rankable` only | modelled gamma exposure (GEX) at spot `> 0` and no zero-gamma within `2%` | spot within `2%` of nearest crossing | spot GEX `< 0` and no crossing within `2%` | `dealer_gamma_v3` |
| `S&P 500 breadth` (`breadth`, co-sign) | Daemon compute from IBKR member daily bars (>= 80% coverage required) | `> 55%` above 50d SMA | `40%` to `55%` | `< 40%` | `spx_breadth_50dma_v1` |

Row rules:
- Daily external publishers (`VVIX`, `HY OAS`, funding) back off from 15m to 4h
  on refusal, flagging a `canary data health` concern after 24h.
- Combined gamma uses the shared band when `SPX` and `SPY` agree; on
  disagreement, red wins if the red index holds >= 50% of gross gamma, else
  yellow (missing/throttled `SPY` or missing `0DTE` does not downgrade a
  rankable `SPX`). Each index's skew-fit median `R^2` prefers `0.75` (`SPX`) /
  `0.70` (`SPY`) and blocks ranking below `0.50`.

## Clusters, witnesses and co-signs

Composite voting counts the six clusters (worst ranked row wins per cluster;
`unavailable`/`computing`/`error` are unranked):
- Stress witnesses (`VIX/VIX3M`, `VVIX`, `HY OAS`, funding; `HY OAS` widening
  `>= 0.50 pp` over 20 observations also opens a warning, whereas level-only
  yellow does not) can initiate warnings independently.
- Co-signs (`HYG/SPY`, `USD/JPY`, gamma, breadth) cap their cluster at yellow
  and report `Context, not a stress reading on its own` (`row_standings`:
  `role`, `red: counts|waiting|context`) unless a witness stands.
- Unreadable witness rule: when a witness row is failed/unavailable/overdue/expired
  alongside a yellow or red co-sign (and no prior confirmation is hidden),
  a calm read upgrades to `early_warning` (`witness_unavailable`, rulebook
  early-warning bucket; co-sign outages do not count toward the 2-cluster blank
  floor while open). Two dark witness clusters or an unattributed defect yield
  `data_quality`. If an outage hides an already-confirmed red witness (`VIX/VIX3M`
  included) whose confirmation held `confirmed_stress`, the row latches its
  earned confirmation, the stage blanks to `data_quality` (`stage_blanked`,
  `outage_hides_confirmation`), and the rulebook holds its confirmed bucket
  (panic on current `SPY` down `>= 7%` is never blanked).

## Input currency classes

| Class | Meaning | Confirmation | Cost |
| --- | --- | --- | --- |
| `fresh` | Current within row cadence (sole allowlisted class for new confirmation). | Earns & keeps | None |
| `not_due` | Window closed (`VVIX` until `09:30` NY post-options-session; `VIX/VIX3M` 5m from `09:31` NY; scheduled gamma until `30m` past next options open; `USD/JPY` outside Sun `17:15` - Fri `17:00` NY or during `17:00-17:15`). | Keeps prior only | None |
| `pending` | In-flight refresh (`30m` gamma at options open, `GammaPublicationWindow`; `90m` breadth post-close). | Drops (`data_refresh_pending`) | None |
| `stale` | Past window or failed due refresh within tolerance (including `VIX3M` carried `<= 15m` while `VIX` move `< 1%`, `vix3mCarryMaxAge` / `vix3mCarryMaxVIXMovePct`). | Drops (`data_stale`) | Degrades readiness |
| `overdue` | Missing expected observation, untyped input, missed session, non-cadence gamma block, or past `max_age_seconds` (`4d` `vol`/`fx`/`breadth`, `7d` `credit`/`funding`, `3d` `gamma`). | Drops (`data_overdue`) | Data-quality defect |

One impaired/defective cluster degrades readiness and appends
`lifecycle.governors[]`; two (`RegimeCurrencyBlankFloor`), an unattributed
defect, or a defect in the stage's supporting evidence yields `data_quality`.

## Confirmation eligibility and severity governance

### Eligibility gates

Reds confirm stress only when `fresh` and meeting either fast depth immediately
or minimum depth across required New York sessions (`regimeGates` in
`internal/rpc/history_index.go`, inclusive bounds; eligibility latches for the
red streak while freshness stays `fresh`/`not_due`; unconfirmed reds appear in
`lifecycle.unconfirmed`, and in `lifecycle.suppressed` when muted co-signs or
under `data_quality`):

| Row | Minimum depth | Fast depth | Sessions | Exit red |
| --- | --- | --- | --- | --- |
| `VIX/VIX3M` | `>= 1.00` | `>= 1.05` | `2` | `< 0.98` |
| `VVIX` | `>= 110` | `>= 120` (all reds) | `2` | `< 115` |
| `HYG/SPY` | `HYG` `>= 0.25%` below 50d SMA | `>= 1.0%` below | `2` | `HYG >= 50d SMA` |
| `HY OAS` | Red band | `>= 6.5` | `1` | `< 5.25` and widening `< 0.85 pp` |
| `Funding` | Red band | `>= 105 bp` | `1` | `< 65 bp` |
| `USD/JPY` | Red band | `>= 7.0%` | `1` | `< 1.5%` |
| `Dealer gamma` | Gross-gamma-weighted signed depth `>= 0.5%` | `>= 4.5%` or all-short profile | `1` | `< -0.5%` |
| `Breadth` | `<= 38%` | `<= 30%` | `2` | `>= 45%` |

### Two independent VIX3M sources

Because off-hours broker quotes repeat the last index tick undated, off-hours
`VIX3M` serves Cboe's dated daily close and records `vix3m_cross_check`
(`vix3m_source`, `vix3m_official`, `vix3m_official_date`, `vix3m_gateway_last`):
`agree`, `official_only` and 1-session `pending_publication` classify `not_due`,
while `disagree` (`vix3m_source_disagreement`) and `unverified`
(`vix3m_official_close_pending` / `vix3m_official_close_unavailable`; plus
`vvix_official_close_pending`) classify `overdue`.

### Severity governance and closed-date tape gating

Post-stage governors (`lifecycle.governors[]`; current-print `panic` exempt
from governors 1 and 2): (1) `pending_backtest` confirmations without a fresh tape co-sign
(`SPY <= -1.5%`, `VIX >= +10%` or same-session term inversion) step down one
rung (`confirmed_stress` -> `watch`); (2) stale/partial/degraded confirming
clusters (or single `not_due`-carried confirmation) cap at `watch`; (3) all
three witness clusters (`vol`, `funding`, cash `credit`) eligible red force
`act` and push alerts regardless of tape. On non-trading dates
(`tape_session_state`), frozen `SPY`/`VIX` prints cannot trigger tape stages,
co-sign or claim panic exemptions (day-changes report 2-close spans via
`spy_change_basis`/`vix_change_basis` or withhold; rulebook holds the last
trading day's bucket).

## Composite stages, headlines, method notes and calibration

First match wins for stage and `regime.Headline`:

| Stage | Trigger |
| --- | --- |
| `data_quality` | `< 3` ranked clusters or currency blanking rules above (`Market state undefined: data incomplete`, `No usable signal yet`, or `Insufficient signal: too few inputs ready`). |
| `panic` | Current-day `SPY <= -7%`, or `SPY <= -4%` with `>= 1` eligible red (`Confirmed stress regime`, or `Broad stress regime` at `>= 3` eligible reds / `Full risk-off conditions` if all ranked clusters are eligible red). |
| `confirmed_stress` | `>= 2` eligible red clusters; `1` eligible red + (`SPY <= -2.5%` or `VIX >= +20%`); or `SPY <= -4%` + `>= 2` clusters `>= yellow` (`tape` recorded in `confirmed_by` when all reds are co-signs). |
| `early_warning` | `1` eligible red; provisional/non-standing witness red; `HY OAS` widening `>= 0.50 pp`; `>= 3` clusters `>= yellow` (with `>= 1` witness yellow); dark witness + yellow/red co-sign; or `SPY <= -1.5%` / `VIX >= +10%` (`Stress signal present`, `Watch: one unconfirmed stress signal` / `unconfirmed stress signals`, or `Elevated stress watch`). |
| `opportunity` | Zero reds, `<= 1` yellow, `>= 3` ranked, `SPY >= +1.5%` and `VIX <= -10%` (context only; `Normal regime`). |
| `stabilization` | Zero reds, `1-2` witness yellows, and `SPY >= +1%` or `VIX <= -10%` (`Normal regime`). |
| `quiet` | Default (`Normal regime`). |

Method and journal contracts: gamma samples the 6 nearest expiries, strikes
within `+-10%` of spot (max `80`/expiry) and a `+-15%` spot sweep under the
calls-long/puts-short model (missing open interest, OI, is excluded from GEX and
disclosed in `warning_details`; MOVE excluded until a licensed contract exists). Decision
snapshots dedupe by semantic fingerprint (hourly heartbeat) into `daemon.db`
tagged with `currency_policy` (`regime-currency-v1` from `2026-07-31`,
`regime-currency-v2` with due-time gamma, bumped via
`RegimeCurrencyPolicyVersion`; disable via
`canary settings set regime.journal.enabled=false`). Dropping `pending_backtest`
requires multi-month labelled episode recall/false-alarm calibration,
regression tests and a version bump here.
