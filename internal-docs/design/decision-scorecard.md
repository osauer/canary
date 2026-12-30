# Decision ledger and scorecard

The scorecard measures how much evidence there is that a sleeve's trades carry
information. A sleeve is a part of the book kept apart for risk accounting
([Sleeves](mandate-risk-budget.md#sleeves)). The scorecard scores each
decision, then weighs the evidence per sleeve. The daemon owns the verdict and
serves it with uncertainty bands, never as a single badge.

The verdict is read through `scorecard.read`, `canary scorecard` and
`canary_scorecard`. The gate thresholds are proposals compiled into
`internal/scorecard/model.go`; the owner has not decided them. The code is in
`internal/scorecard`, `internal/daemon/decisioncloses` and
`internal/daemon/scorecard_*.go`.

## Owner decisions

- Per-decision scoring is approved, for the machine's strategies (the
  rule-based strategies of the [strategy register](strategy-register.md)) as
  for the owner's.
- It is a bounded exception to the owner's refusal of a skill score or hit rate
  in Edge, Canary's look back at the broker statements
  ([Edge](../../docs/understand/edge.md)). Edge itself stays as it is.
- Every strategy, the owner's included, is scored on one scale.
- Never ask the owner to declare a purpose or thesis. Decisions are derived
  from broker fills.

## Ledger

The ledger holds the decisions the scores are computed from.

- It keeps one record per position change, per contract and sleeve. The
  records come from the statement trades Edge reads (`edge.PositionChanges`)
  and are append-only in `daemon.db` (`scorecard/ledger`).
- The decision id is a hash of the fill on the statement's US Eastern wall
  clock. The sleeve is not part of it, so a fill keeps its id when it is
  reclassified.
- Broker identifiers stay in the daemon row. The served result carries only
  the opaque id.

### Streams

- `entries` (opens and adds) is the only gated stream.
- `exits` is reported and never gates, because many exits are not
  discretionary.
- A decision on a broad index product (`scorecard.IndexUnderlying`) goes to
  `index_entries` or `index_exits`. So does a decision on an underlying whose
  pre-entry R² on SPY (the share of its moves that SPY explains) reaches
  `IndexRSquared`. These streams are read as market
  timing or a hedge, and are never gated.

### The rule sleeve

Fills that Canary's rules or the broker's option lifecycle produced belong to
the `rule` sleeve (`scorecardSleeveResolver`). They count for no owner stream,
and the rule sleeve is never evidence for any sleeve.

Two machine sleeves are scored like the owner's, gate included:

- a `core_rebalance` fill is the `core` sleeve;
- a `strategy_rebalance` fill takes its register entry's sleeve.

Open: it is not established whether the journal path can tag an owner fill as
`rule` (`strategy-register.md`, section 5).

Some fills are read as the owner's because nothing can classify them:

- a lifecycle delivery without an `OptionEAE` row (the statement's record of
  an option exercise, assignment or expiry);
- a stop resting at the broker outside Canary's journal;
- an order older than the journal's 400-day read;
- any fill while a journal read is withheld at its 10,000-record cap.

The coverage counts never say the owner stream is clean of rule fills.

## History

The scores need daily closes for each underlying, for SPY and for the sector
funds. They are fetched on the background lane, inside the shared IBKR budget.

- Missing history makes a score unknown. It is counted, never imputed.
- A failed read keeps the last good closes and is retried. The result lists it
  (`history.failures`).

## Scores per decision

Each decision is scored at horizons of 5, 10 and 21 sessions. 10 is the
primary horizon.

- **Direction.** How far the underlying moved the decision's way, in units of
  its own daily noise. The move is net of SPY. Where the sector is known and
  its fund's history covers the window, it is net of the sector fund too
  (`entry.market_adjustment`: `spy_sector` or `spy`). This score is the
  decision's z. β is the underlying's sensitivity to the market and σ its
  daily noise. β and σ come from the 252 sessions before the decision, at
  least 60 of them; nothing after entry enters them. Entry is the close of
  the execution session, not the fill.
- **Realised against implied** and **wrapper** (options). Both read the option
  close to close, from the execution session's close, as the direction score
  does.
  - The implied volatility and the delta come from the option's statement mark
    on the execution day against the underlying's close that day, never from
    the fill. A fill is an intraday price and the daemon keeps no price of the
    underlying at the fill. A fill set against a close mixes two moments: the
    move between them lands in the implied volatility and in the wrapper's
    option leg.
  - The wrapper ends at the horizon's close, at an option event or at the last
    close the position was held. Each is a statement mark or the event's value.
  - The reading is unknown without a statement mark on the execution day
    (`entry_mark_unavailable`; a decision older than the first retained daily
    statement has none), when the position was closed before a second close
    (`closed_before_next_close`), or where nothing values the end
    (`mark_unavailable`).
- **Slippage.** The half-spread paid, taken from the quote retained at the fill
  (`internal/daemon/fillquotes`). The quote is matched by execution id,
  then by contract and time within five minutes. One record never counts for
  two decisions. A fill before `scorecard.FillQuoteCaptureSince` has no quote
  and never will.

## Evidence per sleeve and stream

### Units and overlap

The unit of evidence is a name-week: one underlying's decisions in one sleeve,
stream and ISO entry week count once, through their mean z.

Units whose horizons overlap share returns, so the statistics read the
effective sample (`scorecard.EffectiveSample`). For the same name the overlap
counts in full; across names it is scaled by `CrossNameResidualCorrelation`.
Index-stream units all count as the same name.

### The directional score

The measure is the mean z per unit. It is not an information coefficient, and
no correlation is estimated.

### Statistics

- An e-value: evidence that the decisions carry information, which stays
  valid however often it is read.
- A futility e-value against `FutilityScore`, the smallest score worth a risk
  allocation.
- A placebo: the units' signs are redrawn 200 times. If the shuffles reach the
  bar too often, the evidence is in magnitudes, not directions, and the stream
  is not established.
- The Holm correction, which raises the bar when several sleeves are tested
  at once, applies once more than one sleeve has units in its entries stream
  at the primary horizon (`applyHolm`). The rule sleeve never
  counts as one of those sleeves; the `core` and register sleeves do.

### Option readings

- The wrapper's mean carries a 95% interval that redraws whole runs
  (`overlapRuns`): the name-weeks of one name whose horizons overlap, cut at
  two horizons' length. The decisions of one name-week share one underlying
  move and neighbouring weeks share most of it, so an interval that redraws
  decisions one by one is too narrow. Fewer than two runs give no interval.
- For bought options only the interval's low end holds its stated rate. The
  mean rests on rare large gains that most samples lack, so the interval sits
  wholly below zero for about one no-skill book in ten. No redraw of the same
  sample repairs that: redraws by name-week, by name, by week and
  studentized were measured and none did.
- The realised-against-implied median is served with a no-skill band
  (`noSkillMoveBand`) and is never read against 1: fairly priced options read
  about 0.67 at the median for normal moves. The band prices each option at
  its name's own volatility before entry and moves each horizon back into the
  name's closes before entry, one shift per block of entry weeks. Its width
  (`NoSkillMoveBandShare`, the central 98% of 1,000 redraws) is the one at
  which it held a no-skill book's median in about 95 of 100 synthetic books;
  one year of closes per name is a finite reference, and the central 95% held
  it in about 91.
- The wrapper's stock leg pays no financing, so at a positive rate a fairly
  priced bought call reads a little below zero. Not corrected; no owner
  decision yet.

### Witness

Synthetic books with a planted truth run through `Evaluate`
(`internal/scorecard/witness_readings_test.go`): normal returns, options
priced by Black-Scholes on the volatility to come, fills drawn inside the
session. `SCORECARD_WITNESS_BOOKS` sets the number of books; the gate runs
120 where the table says 600.

| Planted | Reading | 5 sessions | 10 | 21 |
|---|---|---|---|---|
| No skill, fair prices, rate 0 | wrapper mean | -1.0 ± 1.4 | +1.1 ± 3.1 | +6.4 ± 7.3 |
| | interval wholly above zero (2.5% stated) | 2.3% | 1.7% | 2.0% |
| | interval wholly below zero (2.5% stated) | 10.2% | 9.2% | 7.2% |
| No skill, fair prices, the scorecard's rate | realised/implied median | 0.678 | 0.678 | 0.678 |
| | inside its no-skill band (95% stated) | 97.5% | 95.2% | 94.5% |
| | band on average | 0.55 to 0.82 | 0.54 to 0.84 | 0.51 to 0.88 |
| Options priced at 75% of the volatility to come | realised/implied over the band's middle (planted 1.333) | 1.340 ± 0.005 | 1.342 ± 0.006 | 1.339 ± 0.007 |
| | books read over the band | 86% | 75% | 60% |
| | wrapper interval wholly above zero | 91% | 77% | 60% |
| Fills timed one daily standard deviation ahead of the close | wrapper mean | -1.6 ± 1.3 | -3.0 ± 2.9 | -5.0 ± 7.4 |
| | interval wholly above zero (2.5% stated) | 2.0% | 1.5% | 2.0% |

A planted directional score of 0.30 is read as 0.304 ± 0.005 at the primary
horizon. 600 books a row; ± is one standard error
across books. The last planted truth is intraday timing with no option
advantage: read from the fill it would count as wrapper, read close to close
it does not.

Tolerances are fixed in the test before it runs: a rate may exceed its stated
value by three binomial standard errors, a mean may differ from its planted
value by three standard errors.

### Distance

`units_to_establish` is the whole effective sample the e-value gate needs at
the current score. `weeks_remaining` is what is left of it at the current
pace, and is what a surface prints. `weeks_to_establish` is the whole span
counted from zero, kept for readers of the older key.

### Gates

These gates are proposed and await the owner's decision.

- `established` needs all of these:
  - an e-value of at least 20;
  - at least 60 effective units, over at least 26 entry weeks;
  - P(score > 0) of at least 0.975;
  - the placebo within 5%, with a spread within 1.2;
  - the same sign of mean z in both chronological halves, and in up and down
    markets.

  Every component is served (`gates`).
- `futile` needs at least 60 effective units and a futility e-value of at
  least 20.
- Otherwise the stream is `accruing`.

A sleeve is never called skilled before `established`.

### Power

These figures come from synthetic data (`internal/scorecard/power_test.go`,
200 paths over 20 years). The times are lower bounds, because the consistency
gates are left out.

| True score | Names a week (pool) | Established, median / 80th | Established | Futile |
|---|---|---|---|---|
| 0 | 6 (30) | none | 2% | 71% |
| 0.05 | 6 (30) | none | 40% | 3% |
| 0.05 | 12 (60) | 16.3 y / none | 59% | 3% |
| 0.10 | 6 (6) | 7.2 y / 12.9 y | 94% | 0% |
| 0.10 | 6 (30) | 5.3 y / 9.7 y | 98% | 0% |
| 0.10 | 12 (60) | 3.9 y / 7.0 y | 99% | 0% |

The first gate established a true 0.10 on about a quarter of paths, and killed
it on up to a quarter. Telling a true 0.05 from zero needs about 4,000
effective units. Only breadth changes that.

### Deprecations

The first gate's keys are still served beside the new ones: `clusters`,
`mean_z`, `p_ic_above_*`, `clusters_to_establish`, `gates.clusters` and the
per-horizon `slippage_bp`. They are deprecated and still served. Removing
them changes the served output and needs the owner's ack.

`weeks_to_establish` is served beside `weeks_remaining`: it is the
whole span from zero, which read as the wait still ahead.

## Surfaces

`scorecard.read` serves the publication the worker saved. Readers never compute
a score. A build that changes what a served figure means raises
`scorecardPublicationVersion`. The previous build's publication is then not
served, and the read is `backfilling` (`snapshot_pending`) until the first pass
has run. Without an IBKR Flex query configured (the statement report Edge
reads; [reporting setup](../../docs/start/reporting.md)), the read is
`unavailable` (`flex_configuration_required`). The worker runs after start,
every two hours, and after every Edge rebuild pass (`kickScorecardRebuild`).
A pass that finds the same scores moves only its times. The read shows them at
once; the disk gets them under the kind's save rule or at an orderly stop.
