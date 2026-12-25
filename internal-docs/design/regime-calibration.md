# Regime calibration

The Regime read tells the owner whether the market is calm, under stress or
in panic. It does this from a set of rows (VIX term structure, credit
spreads, funding and others), each of which can turn red. This page keeps
the decisions behind that read: which reds may confirm stress, how severity
is capped, what the decision record must keep, and what is still open.

None of the thresholds here is calibrated yet. Every threshold set is still
`pending_backtest`.

The reader-facing contract (rows, bands, stage triggers, headline table) is
[regime-dashboard.md](../../docs/docs/internals/regime-dashboard.md). Its
section "How inputs report currency" covers currency: whether a row's data is
up to date. This page keeps what that page and the code do not: the
decisions, the evidence behind them, and the open questions. Code comments
cite the parts below by number, so the numbering is fixed.

Some terms used throughout:

- A **stress witness** is a row that measures stress directly. A
  **co-sign** is a row that confirms stress only beside a standing witness;
  Part 8 says what a co-sign does when no witness stands, and lists which
  row is which.
- A red is **eligible** when it may count toward confirming stress (Part 1).
- A witness **stands** when its red is eligible.
- The **tape** is the market's own prints that day, chiefly SPY and VIX.
  A **tape co-sign** is a move on the tape: SPY −1.5% or worse, VIX +10% or
  more, or a same-session term inversion (Part 2). It is not one of the
  co-sign rows in Part 8.
- The **stage** is the read's verdict, such as `early_warning` or
  `confirmed_stress`.
- A **cluster** is the group of rows on one market theme (`vol`, `credit`,
  `funding`, `fx`, `breadth`, `gamma`). The read counts clusters, not rows,
  and inside a cluster the worst ranked row wins.
- A red's **depth** is how extreme its reading is, in the row's own units.
  The gate table in Part 1 gives each row's minimum and day-one depth.
- A **tape arm** is a condition that reads the tape. Two of them, `spy_tape`
  and `vix_tape`, can open a warning without any row (Part 8).
- The stage is **blanked** when it is replaced by `data_quality` because
  required evidence is missing, impaired or out of date. The **blank floor** is two
  impaired or defective clusters (`RegimeCurrencyBlankFloor`).
- A witness is **dark** when its row cannot be read (Part 8 lists the cases).
- Two things **latch**, that is, hold until a stated event. A red's
  eligibility latches for its streak (Part 1). The daemon latches the regime
  stage the rulebook reads, and a `data_quality` stage leaves that latch as
  it was ([trading-rulebook.md](trading-rulebook.md), "Regime set").

## Part 1: Eligibility

### Confirmation policy

These rules decide which reds count. `BuildRegimeLifecycle`
(`internal/rpc/lifecycle.go`) applies them. The cluster bands come from
`BuildRegimeClusterBands` (`internal/rpc/history_index.go`).

- Only an eligible red counts toward `confirmed_stress` and `confirmed_by`.
- A red is eligible when it is deep enough, has lasted long enough, and its
  row is `fresh`. A red at its day-one depth is eligible on its first
  session.
- A co-sign red counts only beside a standing stress witness (Part 8).
- Panic needs a fall on the tape. Reds alone, however many, are
  `confirmed_stress`.
- A red that is not eligible stays visible on its row and in
  `lifecycle.unconfirmed`. Only a witness's red of that kind opens
  `early_warning`, and only while the required inputs are usable.
- Broken or overdue evidence is `data_quality` ("Market state undefined —
  data incomplete"), never a weak market warning.
- A confirmed stress or panic proven on current evidence is kept when an
  unrelated input breaks, as long as the breakage stays below the blank floor
  of two clusters. Readiness then shows as degraded.
- The severity governor (Part 2) then caps what the stage may demand. It
  records every cap in `lifecycle.governors[]`.

Eligibility latches for the life of the red streak. Once eligible, a red
stays eligible until the band leaves red, even if the reading falls back
inside the minimum depth. Currency is not latched, with one exception: a red
keeps its eligibility through its own `not_due` window, while its source's
publication window is closed and no newer reading can exist (Part 8).

### Gates and thresholds

No number in this table is calibrated. The code is the copy that counts:

- Bands are published from `regimeThresholdTexts`, and gates from
  `regimeGates`, both in `internal/rpc/history_index.go`.
- The red exits are the `ExitHoldsRed` methods in
  `internal/daemon/regimecore/indicators.go`.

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

- All eight sets are `pending_backtest`. `HeuristicThresholds` is the only
  constructor. The day-one depths are the least grounded numbers here.
- The VVIX and funding yellows are transitions, not zones. Each needs the
  level plus a rise (`vvixRise5DPct`, `fundingRise5Bps`). A missing rise
  holds yellow. This follows the rule for cash credit: unknown cash evidence
  never softens a live warning.
- Streak sessions are New York trading days. A session held red by the exit
  rule counts. A missing streak entry counts as session 1.
- Exit rules are applied once, in the daemon, so the served band already
  includes them. No reader re-bands a served row. `internal/regimerows` keeps
  a raw fallback only for a row that carries no served band.
- Row bands and policy are separate. A cluster can read yellow while its row
  reads red, and the row's `band_reason` must say why.

**HYG/SPY judges settled closes only.** Entry, red and exit all compare
HYG's latest settled close with the mean of its 50 settled closes. They
compare SPY's close of that session with its highest high of 252 settled
sessions. A bar of a session not yet settled is never read; a session
settles at the close plus `settleAfterClose`
(`internal/daemon/regimecore/settled.go`). Live quotes stay on the row and are
never banded.

**Dealer gamma depth.** A wholly short profile with no crossing is the
extreme: depth 100, eligible on day one. On the combined SPY+SPX scope, the
depth is the mean of the per-index depths, weighted as the band vote weighs
them (`rpc.GammaIndexWeight`). A wholly short leg enters that mean at full
weight. A wholly long leg has no depth and is left out.
`rpc.GammaCombinedGapPct` differs on purpose: it reports a measured distance
and skips a leg with no crossing.

## Part 2: Stages and severity

The stage triggers and the headline table are in regime-dashboard.md,
"Composite logic". The code is `BuildRegimeLifecycle` and
`regime.Headline`. `regime.WarningOpeners` names what opened a
warning. These rules are not visible in the tables:

- **Tape needs a trading date.** SPY and VIX day-change prints freeze on
  closed dates. So every tape arm requires
  `tape_session_state != closed_date` (`rpc.TapeSessionFor`). Outside the
  embedded calendar this check fails open. The rulebook's stage latch skips
  closed-date snapshots.
- **Panic needs a current SPY print.** `rpc.RegimeSPYTapeCurrency` decides
  this for every reader. A print dated within the current New York trading
  date is current, whether live or frozen after the close. Without one, the
  vote counts no SPY move, so the stage is `confirmed_stress` when that is
  proven. A panic the vote reaches may also fail to prove itself because an
  input is impaired. The stage then falls back to `confirmed_stress` when
  that can be proven
  (`regimeLifecycleFallBack`: `stage_downgraded`, `tape_not_current`). A
  panic on a current print at −7% or worse is exempt from the blank floor.
- **A stress stage never drops below the confirmed bucket because an input is
  impaired.** If it proves nothing, it is blanked to `data_quality` and the
  rulebook latch holds.
- **Timing follows eligibility.** Only an eligible red is stamped
  `contemporaneous`. An overdue reading stays visible with
  `confirmed: false`.
- **An outage never reads calmer than the confirmation it hid.** Suppose an
  outage hides a red that had confirmed, and the snapshot, re-read with those
  reds counted, is confirmed stress. Then the stage blanks (`stage_blanked`,
  `outage_hides_confirmation`). The rulebook latches the worse of its held
  bucket and the bucket of the stage the blank replaced
  (`raisedByOutageFloor`). The raise reads no stage, so the raised latch
  has no time and counts as carried: a rule applies the worse of its limits
  and the calm ones, and stock additions and plan entries wait. It stays until
  a trading-date snapshot reads a stage again. On a closed date the latch holds
  as it is.

The severity governor (`applyRegimeSeverityGovernor`) decides how loudly a
stage speaks: watch, act or urgent. It tests the exemption in item 3 first,
then the two caps in order:

1. **Provenance cap.** While a confirming cluster's threshold set is
   `pending_backtest`, `confirmed_stress` reads watch, not act. Two things
   lift the cap: a tape co-sign in the same snapshot (SPY −1.5% or worse,
   VIX +10% or more, or a same-session term inversion), or every confirming
   set being promoted. Panic on a current tape reads urgent.
2. **Quality cap.** A confirming cluster that is not current caps severity at
   watch (`confirming_cluster_quality`). Current means `fresh`, with clean
   data quality and source health. A cluster that keeps its confirmation
   through its own `not_due` window caps only when fewer than two current
   clusters confirm. A defect outside the confirming set does not cap. That
   gap is accepted, since it only errs toward caution.
3. **Three standing stress witnesses page.** Here, to page is to send the
   owner a push alert. When equity volatility, funding and cash credit are
   all eligible red and standing, `confirmed_stress` is exempt from both caps
   and reads act. Co-signs do not count. A dark witness (one whose row cannot
   be read) does not stand. The stage stays `confirmed_stress`.

Tone follows the governed severity, not the stage. A capped
`confirmed_stress` keeps its label and renders as watch. A co-sign's red or
yellow changes neither the headline nor the tone; its sentence is
`rpc.RegimeContextNote`.

Accepted cost: a slow, deep credit bleed that moves no tape sits at
`confirmed_stress` / watch. It stays there until a tape co-sign, a
promotion, or the third witness.

Not built: a stage dwell, which would hold `confirmed_stress` for one
session before easing. No flap has been observed, and a dwell would hold a
headline on evidence that has gone stale. If one is added, it must re-check
that the held stage's evidence is still eligible.

## Part 3: Currency

Replaced by "How inputs report currency" in
[regime-dashboard.md](../../docs/docs/internals/regime-dashboard.md).
The served age bounds per cluster are `RegimeSourceMaxAgeSeconds`
(`internal/rpc/lifecycle.go`). Served rows carry no ticking age field. The
app hashes the monitor result to detect change, so clients derive age from
`as_of`.

## Part 4: Decision corpus and promotion

The decision corpus is the daemon's stored record of Regime decisions. It
is the evidence a threshold set needs before it can leave
`pending_backtest`.

- `daemon.db` holds one append-only typed event per regime snapshot whose
  semantic fingerprint changed, plus an hourly heartbeat
  (`internal/daemon/regimecore/decision_journal.go`). Events are never read back as
  current decision authority. There is no file journal, rotation or second
  store.
- The payload version is `decisionLineVersion`. Each event carries
  `currency_policy`, and each row its `thresholds_label`. So the corpus can
  be split by the policy and thresholds a decision ran under. Never pool
  days across either.
- A change to the stage vote has no marker of its own. Split the corpus at
  the install, by date and commit. Splits so far: 2026-10-05, and 2026-11-18
  (the roles change; `vvix_daily_v2` to `_v3` marks the same install).
- The lifecycle fingerprint is `lifecycle-fp-v3`. Governors enter it as
  action and reason only. It carries no ages, depths or raw readings. A
  version bump re-keys every reader that dedupes on it, once. On the first
  start after a bump, the alert producer refuses the retained snapshot
  (`evidence_fingerprint_invalid`) until the next publication.
- History imported at the SQLite cutover is stored as observations with
  `decision_eligible=false`, never as decisions or current state.

**Promotion criteria** (binding for leaving `pending_backtest`). A set needs
all three:

- at least six months of decision events, including one labelled stress
  episode or a documented near-miss set;
- a measured false-alarm rate and recall against those labels;
- a written delta in regime-dashboard.md that bumps the set's version label.

The history replay behind Part 8 does not meet this.

## Part 5: One copy of each rule

The vote, row roles, gates, published band texts and headline wording each
have one copy, in `internal/rpc`. The band classifiers are in
`internal/daemon/regimecore/streaks.go`. The CLI, the stress read, the app and
MCP render served values. `internal/regimerows` repeats the band levels for
its raw fallback (Part 1).

## Part 6: Settings

- `regime.journal.enabled` (default true) turns decision-event collection on
  or off. It is the only regime setting.
- Every gate, co-sign level and age bound stays a code constant until its
  set is promoted. A user-tunable gate would make the corpus incomparable.

## Part 7: Stale lanes overnight

Open question: overnight, with five or six clusters ranked and current,
should stale lanes elsewhere suppress the verdict or only qualify it? It is
not decided. Readings under different model ids must not be pooled. Compare
models on severity, not on stage names.

## Part 8: Roles, the VVIX line, witness health

A Regime warning on every trading day is wrong. This part's fix was tested
against a replay of past market data (below).

### Stress witnesses and co-signs

- **Stress witnesses** measure stress directly: VIX term structure, VVIX,
  funding and the cash credit row. Among the rows, only a witness starts a
  warning. The tape arms (`spy_tape`, `vix_tape`) open one without a row. A
  witness stands when its red is eligible, with no further condition.
- **Co-signs** are the HYG proxy, breadth, USD/JPY and dealer gamma. A
  co-sign red stays red, and may confirm, only while a witness stands.
  Otherwise its cluster reads yellow and the red is context. Co-signs never
  confirm each other. The tape can still confirm when every red is a
  co-sign; `confirmed_by` then names `tape`.
- The roles have one copy, `regimeRowRoles`. Each row's standing is decided
  once, in `BuildRegimeClusterBands`, and served as `row_standings`, which is
  never persisted. The standings are `counts`, `waiting`, `context`, and
  `weak` (a co-sign red that a dark-witness warning names).
- **Cash credit widening opens a warning.** When HY OAS widens by
  `rpc.RegimeCreditWideningYellowPP` over 20 observations on a current cash
  row, it opens `early_warning` (`cash_widening`) without a red. A yellow
  from the level alone opens nothing by itself. A witness at yellow opens
  `three_yellows` when three clusters are at yellow or worse.

The roles rest on a replay of daily closes since 2022-11, kept outside Git.
In it, the HYG proxy was red on 30% of sessions, and the market did no worse
after those sessions than after any other. The witnesses (term inversion,
cash credit widening) preceded deep lows far more often than the base rate.
The replay has no gamma history and only a short breadth history. It votes
once a session, at noon, so it sees no intraday outage.

What still bounds a day that only co-signs foresaw: every witness warns from
its first red session, the tape arms open a warning the same day, and the
rulebook's calm thresholds still apply.

### VVIX red line at 120

The VVIX row turns red at 120 (previously 110) and leaves red below 115
(previously 105).
This is `vvix_daily_v3`, the tighter of the sensitivities the replay
offered, red on 13% of days. The yellow rule and the gate did not change.
So a VVIX red is at its day-one depth on its first session, and the gate's
minimum depth no longer binds. The band stays `pending_backtest`, because
the decision rests on the replay, not on the forward decisions Part 4
requires.

### Witness health and standing

A witness row is **dark** when it is failed, unavailable, overdue, cannot
band, or is past its age bound (`regimeRowDark`).

- **A dark witness beside a weak co-sign is an early warning**, not "Data
  incomplete". With a dark witness in fewer than two witness clusters and a
  current co-sign at yellow or red, the opener `witness_unavailable` makes a
  calm stage `early_warning` at watch. Two dark witness clusters, or a defect
  no cluster owns, are `data_quality`. While the warning is open, only
  witness clusters count toward the blank floor.
- **A short VIX3M carry is not dark.** A row typed `stale` inside the carry
  tolerance degrades readiness only. A co-sign-only day shows "Normal
  regime", amber, with the context sentence.
- **A witness is judged by its own row**, not by a cluster-mate's outage.
- **An eligible witness red stands whatever the tape does.** No separate
  equity-volatility corroboration is required.
- **A confirmed stress does not rest on co-signs beside a broken witness.**
  A co-sign red survives a broken input only beside a witness standing on
  current or scheduled evidence. Otherwise the stage is blanked and the
  latch holds.
- **The widening is judged by the cash row**, whatever the proxy row beside
  it can serve.
- **A red keeps the eligibility it earned through its own `not_due`
  window**, for witnesses and co-signs alike. It follows the outage rule in
  Part 2. Overdue, stale, pending or failed evidence drops it. Accepted
  cost: a co-sign red from the prior date can confirm a witness red that is
  new today. Severity still falls from act to watch at the close, because
  the term-inversion co-sign needs a same-session row.
- **A reading not yet published is not dark.** VVIX's next close is due at
  09:30 New York the morning after the next options session
  (`volOfVolDue`). VIX3M has `vix3mOpenGrace` from 09:31 to print
  (`internal/daemon/regimecore/indicators.go`).

## Open

1. HYG's 50DMA uses unadjusted closes. So each monthly distribution pushes
   the proxy a few tenths below its average in a flat market, past the 0.25%
   floor. A dividend-adjusted series or a HYG/IEI ratio would remove the
   bias, but it changes the series and the streak history. This is the
   operator's decision, and it is not yet made.
2. HYG depth: keep 0.25% / 1.0%, or scale by realised volatility at the cost
   of explainability? Not decided.
3. The label at two eligible reds: "Confirmed stress regime" is what ships.
   The alternative, "Broad stress regime", is undecided.
4. The Part 7 question on stale lanes overnight.
5. Unverified: that Cboe's daily file carries the VVIX close by 09:30 the
   next morning. If it is later, the row reads overdue each morning until
   the file is read.
6. Unverified: whether the gateway stamps a pre-market frozen SPY print with
   the prior session's time or the request time. With the request time, a
   prior session's move would read as today's until the open.
7. Not re-measured since the cadence fixes: how often a witness is dark
   beside a co-sign red (about 20% before them).
8. Known and unchanged: the page-hold after a restart is taken from the
   stored lifecycle, even when its evidence is refused.
9. MOVE and rates volatility are not an input.
