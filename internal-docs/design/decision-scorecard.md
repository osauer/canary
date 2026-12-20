# Decision ledger and scorecard

The scorecard measures how much evidence there is that a sleeve's trades carry
information. A sleeve is a part of the book kept apart for risk accounting
([Sleeves](mandate-risk-budget.md#sleeves)). The scorecard scores each
decision, then weighs the evidence per sleeve. The daemon owns the verdict and
serves it with uncertainty bands, never as a single badge.

The verdict is read through `scorecard.read`, `canary scorecard` and
`canary_scorecard`. The gate thresholds are proposals compiled into
`internal/scorecard/model.go`; the owner has not decided them. The code is in
`internal/scorecard` and `internal/daemon/scorecard_*.go`.

## Owner decisions

- Per-decision scoring is approved, for the machine's strategies (the
  rule-based strategies of the [strategy register](strategy-register.md)) as
  for the owner's.
- It is a bounded exception to the owner's refusal of a skill score or hit rate
  in Edge, Canary's look back at the broker statements
  ([Edge](../../docs/docs/understand/edge.md)). Edge itself stays as it is.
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
- **Realised against implied** and **wrapper** (options): unknown where no
  mark, closing fill or option event values the option.
- **Slippage.** The half-spread paid, taken from the quote retained at the fill
  (`internal/daemon/fill_quotes.go`). The quote is matched by execution id,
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

## Surfaces

`scorecard.read` serves the publication the worker saved. Readers never compute
a score. Without an IBKR Flex query configured (the statement report Edge
reads; [reporting setup](../../docs/docs/start/reporting.md)), the read is
`unavailable` (`flex_configuration_required`). The worker runs after start,
every two hours, and after every Edge rebuild pass (`kickScorecardRebuild`).
