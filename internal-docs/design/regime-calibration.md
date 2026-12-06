# Regime calibration

The decisions behind the Regime read: which reds may confirm stress, how
severity is capped, what the decision corpus must keep, and what is still
open. For anyone changing a regime threshold, gate, stage rule or the
decision events. Built and live; every threshold set is still
`pending_backtest`. Checked against the code 2026-12-06 09:56 CET.

The reader-facing contract (rows, bands, stage triggers, headline table) is
[regime-dashboard.md](../../docs/docs/internals/regime-dashboard.md). Input
currency is [regime-input-currency.md](regime-input-currency.md). This file
keeps what those and the code do not: the decisions, their dates, the
evidence they rest on and the open questions. Part numbers are cited from
code; do not renumber.

The mechanism exists because of 2026-06-12: a 7 bp HYG break one session old
and a prior-evening gamma result confirmed each other into "Broad stress
regime / act" against a green tape.

## Part 1: Eligibility

### Confirmation policy

`BuildRegimeLifecycle` (`internal/rpc/lifecycle.go`) applies it; the cluster
bands come from `BuildRegimeClusterBands` (`internal/rpc/history_index.go`).

- Only an eligible red counts toward `confirmed_stress` and `confirmed_by`. A
  red is eligible when it is deep enough, has lasted long enough and its row
  is `fresh`. A red at its day-one depth is eligible on its first session.
- A co-sign red counts only beside a standing stress witness (Part 8).
- Panic needs a fall on the tape. Reds alone, however many, are
  `confirmed_stress`.
- A red that is not eligible stays visible on its row and in
  `lifecycle.unconfirmed`. Only a witness's opens `early_warning`, and only
  while the required inputs are usable.
- Broken or overdue evidence is `data_quality` ("Market state undefined —
  data incomplete"), never a weak market warning. A confirmed stress or panic
  that is proven on current evidence survives an unrelated defect below the
  blank floor of two clusters, with readiness degraded.
- The severity governor (Part 2) then caps what the stage may demand and
  records every cap in `lifecycle.governors[]`.

Eligibility latches for the life of the red streak: once eligible, a red
stays eligible until the band leaves red, even if the reading falls back
inside the minimum depth. Currency is not latched, except that a red keeps
its eligibility through its own `not_due` window (Part 8).

### Gates and thresholds

No number in this table is calibrated. Bands are published from
`regimeThresholdTexts` and gates from `regimeGates` (both
`internal/rpc/history_index.go`); the red exits are the `exitHoldsRed`
methods in `internal/daemon/regime_indicators.go`. The code is the copy that
counts.

| Row | Role | Threshold set | Red | Sessions / minimum depth / day-one depth | Leaves red |
|---|---|---|---|---|---|
| VIX/VIX3M | witness | `vix_term_structure_v1` | ratio ≥ 1.00 | 2 / 1.00 / 1.05 | ratio < 0.98 |
| VVIX | witness | `vvix_daily_v3` | ≥ 120 | 2 / 110 / 120 | < 115 |
| HY OAS (cash credit) | witness | `hy_ig_oas_v1` | ≥ 5.5 or 20-observation widening ≥ 1.00 pp | 1 / none / 6.5 | < 5.25 and widening < 0.85 pp |
| Funding (CP less T-bill) | witness | `funding_cp_tbill_v2` | ≥ 75 bp | 1 / none / 105 bp | < 65 bp |
| HYG/SPY proxy | co-sign | `hyg_spy_credit_proxy_v1` | HYG close < 50DMA and SPY close ≥ 97% of its 52-week high | 2 / 0.25% below / 1.0% below | HYG closes at or above its 50DMA |
| USD/JPY | co-sign | `usd_jpy_carry_proxy_v1` | yen +2% or more over the week | 1 / none / 7.0% | < 1.5% |
| Dealer gamma | co-sign | `dealer_gamma_v3` | spot > 2% below gamma-zero, or wholly short profile, or the weighted vote | 1 / 0.5% below / 4.5% below | spot > 0.5% above gamma-zero |
| SPX breadth | co-sign | `spx_breadth_50dma_v1` | < 40% of members above 50DMA | 2 / 38% / 30% | ≥ 45% |

- All eight sets are `pending_backtest` (`HeuristicThresholds` is the only
  constructor). The day-one depths are the least grounded numbers here.
- The VVIX and funding yellows are transitions, not zones: level plus a rise
  (`vvixRise5DPct`, `fundingRise5Bps`). A missing rise holds yellow. Operator
  decision 2026-08-11; it follows that day's rule for cash credit, "unknown
  cash evidence never softens a live warning".
- Streak sessions are New York trading days. A session held red by the exit
  rule counts. A missing streak entry counts as session 1.
- Exit rules are applied once, in the daemon, so the served band already
  includes them. No reader re-bands a served row; `internal/regimerows` keeps
  a raw fallback only for a row that carries no served band.
- Row bands and policy are separate: a cluster can read yellow while its row
  reads red, and the row's `band_reason` must say why.

**HYG/SPY judges settled closes only** (owner decision 2026-11-24 18:26 CET:
"Yes, closes only"). Entry, red and exit read HYG's latest settled close
against the mean of its 50 settled closes, and SPY's close of that session
against its highest high of 252 settled sessions. A bar of a session not yet
settled (the close plus `regimeGateSettle`, `internal/daemon/regime_gate.go`)
is never read. Live quotes stay on the row and are never banded.

**Dealer gamma depth.** A wholly short profile with no crossing is the
extreme: depth 100, eligible day one. On the combined SPY+SPX scope, depth is
the mean of the per-index depths under the weights the band vote uses
(`rpc.GammaIndexWeight`). Human policy decision 2026-08-06: a wholly short
leg enters that mean at full weight; a wholly long leg has no depth and is
left out. `rpc.GammaCombinedGapPct` differs on purpose: it reports a measured
distance and skips a leg with no crossing.

## Part 2: Stages and severity

Stage triggers and the headline table are in regime-dashboard.md, "Composite
logic"; the code is `BuildRegimeLifecycle` and `rpc.RegimeHeadline`.
`rpc.RegimeWarningOpeners` names what opened a warning. Rules the tables do
not show:

- **Tape needs a trading date** (2026-07-19). SPY and VIX day-change prints
  freeze on closed dates, so every tape arm requires
  `tape_session_state != closed_date` (`rpc.TapeSessionFor`). Outside the
  embedded calendar it fails open. The rulebook's stage latch skips
  closed-date snapshots.
- **Panic needs a current SPY print** (2026-11-18). `rpc.RegimeSPYTapeCurrency`
  decides for every reader: a print dated within the current New York trading
  date is current, live or frozen after the close. Without one the vote
  reads no SPY move, so the stage is `confirmed_stress` when that is proven.
  A voted panic that cannot prove itself beside an impaired input falls to
  `confirmed_stress` when that can (`regimeLifecycleFallBack`:
  `stage_downgraded`, `tape_not_current`). A panic on a current print at −7%
  or worse is exempt from the blank floor.
- **A stress stage never drops below the confirmed bucket because an input is
  impaired.** If it proves nothing it is blanked to `data_quality` and the
  rulebook latch holds.
- **Timing follows eligibility.** Only an eligible red is stamped
  `contemporaneous`; an overdue reading stays visible with `confirmed: false`.
- **An outage never reads calmer than the confirmation it hid** (owner
  instruction 2026-11-21 06:54 CET). When an outage hides a red that had
  confirmed, and the snapshot re-read with those reds counted is confirmed
  stress, the stage blanks (`stage_blanked`, `outage_hides_confirmation`) and
  the rulebook latches the worse of its held bucket and the bucket of the
  stage the blank replaced (`rulesRegimeProjectedBucket`).

Severity governor (`applyRegimeSeverityGovernor`). The exemption in 3 is
tested first, then the two caps in order:

1. **Provenance cap.** While a confirming cluster's threshold set is
   `pending_backtest`, `confirmed_stress` reads watch, not act, unless the
   same snapshot carries a tape co-sign (SPY −1.5% or worse, VIX +10% or
   more, or a same-session term inversion) or every confirming set is
   promoted. Panic on a current tape reads urgent.
2. **Quality cap.** A confirming cluster that is not current (`fresh`, with
   clean data quality and source health) caps severity at watch
   (`confirming_cluster_quality`). A cluster that keeps its confirmation
   through its own `not_due` window caps only when fewer than two current
   clusters confirm. A defect outside the confirming set does not cap; that
   gap is accepted, since it only errs toward caution.
3. **Three standing stress witnesses page** (owner ruling 2026-11-18 16:56
   CET: "Yes, keep the page"). When equity volatility, funding and cash
   credit are all eligible red and standing, `confirmed_stress` is exempt
   from both caps and reads act. Co-signs do not count; a dark witness does
   not stand; the stage stays `confirmed_stress`.

Tone follows the governed severity, not the stage: a capped
`confirmed_stress` keeps its label and renders watch. A co-sign's red or
yellow changes neither headline nor tone; its sentence is
`rpc.RegimeContextNote`.

Accepted cost: a slow, deep credit bleed that moves no tape sits at
`confirmed_stress` / watch until a tape co-sign, promotion, or the third
witness.

Not built: a stage dwell (holding `confirmed_stress` one session before
easing). No flap has been observed, and a dwell would hold a headline on
evidence that has gone stale. If added it must re-check that the held
stage's evidence is still eligible.

## Part 3: Currency

Replaced on 2026-07-31 by [regime-input-currency.md](regime-input-currency.md).
The served age bounds per cluster are `RegimeSourceMaxAgeSeconds`
(`internal/rpc/lifecycle.go`). Served rows carry no ticking age field: the
app hashes the monitor result to detect change, so clients derive age from
`as_of`.

## Part 4: Decision corpus and promotion

- `daemon.db` holds one append-only typed event per regime snapshot whose
  semantic fingerprint changed, plus an hourly heartbeat
  (`internal/daemon/regime_decisions.go`). Events are never read back as
  current decision authority. There is no file journal, rotation or second
  store.
- The payload version is `regimeDecisionLineVersion`. Each event carries
  `currency_policy` and each row its `thresholds_label`, so the corpus can be
  split by the policy and thresholds a decision ran under. Never pool days
  across either.
- A change to the stage vote has no marker of its own: split the corpus at
  the install by date and commit. Splits so far: 2026-10-05, and 2026-11-18
  (roles change; `vvix_daily_v2` to `_v3` marks the same install).
- The lifecycle fingerprint is `lifecycle-fp-v3`. Governors enter it as
  action and reason only; it carries no ages, depths or raw readings. A
  version bump re-keys every reader that dedupes on it once, and on the
  first start the alert producer refuses the retained snapshot
  (`evidence_fingerprint_invalid`) until the next publication.
- History imported at the SQLite cutover is stored as observations with
  `decision_eligible=false`, never as decisions or current state.

**Promotion criteria** (binding for leaving `pending_backtest`): at least six
months of decision events including one labelled stress episode or a
documented near-miss set; measured false-alarm rate and recall against those
labels; and a written delta in regime-dashboard.md that bumps the set's
version label. The 2026-11-18 history replay does not meet this.

## Part 5: One copy of each rule

The vote, row roles, gates, published band texts and headline wording each
have one copy in `internal/rpc`; the band classifiers are in
`internal/daemon/regime_streaks.go`. The CLI, the stress read, the app and MCP
render served values. `internal/regimerows` repeats the band levels for its
raw fallback (Part 1).

## Part 6: Settings

- `regime.journal.enabled` (default true) turns decision-event collection on
  or off. It is the only regime setting.
- Every gate, co-sign level and age bound stays a code constant until its set
  is promoted. A user-tunable gate would make the corpus incomparable.

## Part 7: Shadow scoring experiment (2026-08-06)

A continuous strength score ran beside the stage machine and was removed
(decision-line versions 3 and 4 carried it). Its 10.5-hour window held 12
distinct states and no red-band event, so it could not decide whether a score
should replace bands and gates. Deciding that needs at least two independent
stress episodes plus a calm baseline, which is months. Readings under
different model ids must not be pooled. Compare models on severity, not on
stage names: every disagreement in the window had the same served severity.

Open question it raised: overnight, with five or six clusters ranked and
current, should stale lanes elsewhere suppress the verdict or only qualify
it? Not decided.

## Part 8: Roles, the VVIX line, witness health (2026-11-18)

Owner instruction 2026-11-18 08:29 CET: a Regime warning on every trading day
is wrong and needs a fix tested against history. No trading day had read
`quiet` since 2026-10-06, because any red opened a warning and the HYG proxy
was red most days.

### Stress witnesses and co-signs

- **Stress witnesses** measure stress directly: VIX term structure, VVIX,
  funding and the cash credit row. Among the rows only a witness starts a
  warning; the tape arms (`spy_tape`, `vix_tape`) open one without a row. A
  witness stands when its red is eligible, with no further condition.
- **Co-signs** are the HYG proxy, breadth, USD/JPY and dealer gamma. A
  co-sign red stays red, and may confirm, only while a witness stands;
  otherwise its cluster reads yellow and the red is context. Co-signs never
  confirm each other. The tape can still confirm with every red a co-sign;
  `confirmed_by` then names `tape`.
- The roles have one copy, `regimeRowRoles`. Each row's standing (`counts`,
  `waiting`, `context`, or `weak` for a co-sign red that a dark-witness
  warning names) is decided once in `BuildRegimeClusterBands` and served as
  `row_standings`, which is never persisted.
- **Cash credit widening opens a warning.** HY OAS wider by
  `rpc.RegimeCreditWideningYellowPP` over 20 observations, on a current cash
  row, opens `early_warning` (`cash_widening`) without a red. A yellow from
  the level alone opens nothing by itself; a witness at yellow opens
  `three_yellows` when three clusters are at yellow or worse.

Replay finding of 2026-11-18 (`TestRegimeHistoryReplay`, daily closes kept
outside Git, 1,003 sessions from 2022-11-17; outcome is SPY's lowest close in
the next 20 sessions):

| Condition | Share of sessions | Low 5% or more below | 8% or more below |
|---|---|---|---|
| All sessions | 100% | 12% | 3% |
| VIX/VIX3M ≥ 1.00 | 5% | 33% | 14% |
| HY OAS wider by 0.5 pp over 20 observations | 5% of 752 | 44% | 35% |
| VVIX ≥ 110 / ≥ 120 | 12% / 5% | 19% / 21% | 5% / 5% |
| HYG proxy red | 30% | 9% | 0% |
| USD/JPY red | 13% | 14% | 1% |
| Breadth red | 23% of 204 | 20% | 0% |

The proxy was red on 30% of sessions and the market did no worse after it
than after any other. With the change, `quiet` went from 47% to 78% of
sessions and `early_warning` from 40% to 13%; none of the 314 sessions that
stopped warning was followed by an 8% low. Limits: gamma has no history,
breadth covers 204 sessions, the widening evidence is 36 sessions in three
market episodes, and the replay votes once a session at noon so it sees no
intraday outage.

What still bounds a day only co-signs foresaw: every witness warns from its
first red session, the tape arms open a warning the same day, and the
rulebook's calm thresholds still apply.

### VVIX red line at 120

Owner decision 2026-11-18 12:59 CET: asked "Which early-warning sensitivity
should I land?" with the replay in front of them, the owner answered
"Tighter: 13% of days". The VVIX row turns red at 120 (was 110) and leaves
red below 115 (was 105), as `vvix_daily_v3`. The yellow rule and the gate
were not changed, so a VVIX red is at its day-one depth on its first session
and the gate's minimum depth no longer binds. The band stays
`pending_backtest`: the decision rests on the replay, not on the forward
decisions Part 4 requires.

### Witness health and standing

- **A dark witness beside a weak co-sign is an early warning** (owner ruling
  2026-11-18 14:47 CET: "Early warning", not "Data incomplete"). A witness
  row is dark when it is failed, unavailable, overdue, cannot band, or is
  past its age bound (`regimeRowDark`). With a dark witness in fewer than two
  witness clusters and a current co-sign at yellow or red, the opener
  `witness_unavailable` makes a calm stage `early_warning` at watch. Two dark
  witness clusters, or a defect no cluster owns, are `data_quality`. While
  the warning is open only witness clusters count toward the blank floor.
- **A short VIX3M carry is not dark** (owner 2026-11-19 06:19 CET: "Yes,
  apply"). A row typed `stale` inside the carry tolerance degrades readiness
  only. The words a co-sign-only day shows ("Normal regime", amber, the
  context sentence) were approved in the same answer set ("Approve as
  written").
- **A witness is judged by its own row**, not by a cluster-mate's outage.
- **An eligible witness red stands whatever the tape does.** The isolated
  equity-vol corroboration rule is removed.
- **A confirmed stress does not rest on co-signs beside a broken witness.**
  A co-sign red survives a broken input only beside a witness standing on
  current or scheduled evidence; otherwise the stage is blanked and the
  latch holds.
- **The widening is judged by the cash row**, whatever the proxy row beside
  it can serve.
- **A red keeps the eligibility it earned through its own `not_due` window**,
  for witnesses and, since 2026-11-22, co-signs (the owner left the scheduled
  case to be decided 2026-11-22 07:34 CET; it follows the outage ruling of
  2026-11-21). Accepted cost: a co-sign red from the prior date can confirm a
  witness red that is new today. Overdue, stale, pending or failed evidence
  drops it. Severity still falls from act to watch at the close, because the
  term-inversion co-sign needs a same-session row.
- **A reading not yet published is not dark.** VVIX's next close is due at
  09:30 New York the morning after the next options session
  (`volOfVolDue`); VIX3M has `vix3mOpenGrace` from 09:31 to print
  (`internal/daemon/regime_indicators.go`).

## Open

1. HYG's 50DMA uses unadjusted closes, so each monthly distribution pushes
   the proxy a few tenths below its average in a flat market, past the 0.25%
   floor. A dividend-adjusted series or a HYG/IEI ratio would remove the bias
   but changes the series and the streak history. Operator decision, not
   taken.
2. HYG depth: keep 0.25% / 1.0%, or scale by realised volatility at the cost
   of explainability? Not decided.
3. Label at two eligible reds: "Confirmed stress regime" is what ships; the
   alternative "Broad stress regime" was never ruled on.
4. The Part 7 question on stale lanes overnight.
5. Unverified: that Cboe's daily file carries the VVIX close by 09:30 the
   next morning. If it is later, the row reads overdue each morning until the
   file is read.
6. Unverified: whether the gateway stamps a pre-market frozen SPY print with
   the prior session's time or the request time. With the request time a
   prior session's move would read as today's until the open.
7. Not re-measured since the cadence fixes: how often a witness is dark
   beside a co-sign red (about 20% before them).
8. Known, unchanged: the page-hold after a restart is taken from the stored
   lifecycle even when its evidence is refused.
9. MOVE and rates volatility are not an input.
