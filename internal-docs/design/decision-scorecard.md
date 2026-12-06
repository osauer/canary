# Decision ledger and scorecard

The scorecard measures, per decision and per sleeve, how much evidence there is
that a sleeve's trades carry information. It is a daemon-owned verdict
(`scorecard.read`, `canary scorecard`, `canary_scorecard`) with uncertainty
bands, never a single badge. Read this before changing `internal/scorecard` or
`internal/daemon/scorecard_*.go`.

State, checked against the code 2026-12-06 10:07 CET: built. The gate thresholds
are proposals of 2026-10-19 compiled in `internal/scorecard/model.go`; the owner
has not decided them.

## Owner decisions

- 2026-10-14 06:26 CEST: per-decision scoring approved. "Fine to score me, but
  we need to score an algo (or several), I'm just one trader out of many. The
  system should run by itself within risk boundaries." It is a bounded
  exception to the owner's refusal of a skill score or hit rate in Edge
  (2026-09-21, reaffirmed 2026-10-13); Edge itself stays as is.
- 2026-10-14 ~06:55 CEST: "Goal is to identify strategies, review mine, having
  a scoring etc." Every strategy, the owner's included, is scored on one
  scale.
- Never ask the owner to declare a purpose or thesis. Decisions are derived from
  broker fills.

## Ledger

- One record per position change per contract and sleeve, from the statement
  trades Edge reads (`edge.PositionChanges`), append-only in `daemon.db`
  (`scorecard/ledger`).
- The decision id hashes the fill on the statement's US Eastern wall clock, not
  the sleeve, so a fill keeps its id when it is reclassified.
- Broker identifiers stay in the daemon row. The served result carries only the
  opaque id.

### Streams

- `entries` (open, add) is the only gated stream. `exits` is reported and never
  gates, because many exits are not discretionary.
- A decision on a broad index product (`scorecard.IndexUnderlying`), or on an
  underlying whose pre-entry R² on SPY reaches `IndexRSquared`, goes to
  `index_entries` or `index_exits`: market timing or a hedge, never gated.

### The rule sleeve

Fills that Canary's rules or the broker's option lifecycle produced are the
`rule` sleeve and count for no owner stream (`scorecardSleeveResolver`). The
rule sleeve is never evidence for any sleeve. Two machine sleeves are scored
like the owner's, gate included: a `core_rebalance` fill is the `core` sleeve,
and a `strategy_rebalance` fill takes its register entry's sleeve.

- Open: whether the journal path can tag an owner fill as `rule` is not
  established (`strategy-register.md`, section 5).
- Read as the owner's because nothing can classify them: a lifecycle delivery
  without an `OptionEAE` row, a stop resting at the broker outside Canary's
  journal, an order older than the journal's 400-day read, and any fill while a
  journal read is withheld at its 10,000-record cap. The coverage counts never
  say the owner stream is clean of rule fills.

## History

Daily closes for each underlying, SPY and the sector funds are fetched on the
background lane inside the shared IBKR budget. Missing history makes a score
unknown; it is counted and never imputed. A failed read keeps the last good
closes and is retried; the result lists it (`history.failures`).

## Scores per decision

Horizons are 5, 10 and 21 sessions; 10 is primary.

- **Direction.** The underlying's move the decision's way, net of SPY and,
  where the sector is known and its fund's history covers the window, its
  sector fund (`entry.market_adjustment`: `spy_sector` or `spy`), in units of
  its own daily noise. β and σ come from the 252 sessions before the decision,
  at least 60; nothing after entry enters them. Entry is the
  close of the execution session, not the fill.
- **Realised against implied** and **wrapper** (options): unknown where no mark,
  closing fill or option event values the option.
- **Slippage.** The half-spread paid, from the quote retained at the fill
  (`fill-quotes.md`), matched by execution id, then by contract and time within
  five minutes. One record never counts for two decisions. A fill before
  `scorecard.FillQuoteCaptureSince` has no quote and never will.

## Evidence per sleeve and stream

### Units and overlap

One unit is a name-week: one underlying's decisions in one sleeve, stream and
ISO entry week count once, through their mean z. Units whose horizons overlap
share returns, so statistics read the effective sample
(`scorecard.EffectiveSample`): full overlap for the same name, scaled by
`CrossNameResidualCorrelation` across names. Index-stream units are all the same
name.

### The directional score

The measure is the mean z per unit. It is not an information coefficient; no
correlation is estimated.

### Statistics

- An e-value that stays valid however often it is read.
- A futility e-value against `FutilityScore`, the smallest score worth a risk
  allocation.
- A placebo: the units' signs are redrawn 200 times. If the shuffles reach the
  bar too often, the evidence is in magnitudes, not directions, and the stream
  is not established.
- The Holm correction applies once more than one sleeve has units in its
  entries stream at the primary horizon (`applyHolm`). The rule sleeve never
  is one; the `core` and register sleeves are.

### Gates

Proposed 2026-10-19; awaiting the owner's decision.

- `established`: e-value at least 20, at least 60 effective units over at least
  26 entry weeks, P(score > 0) at least 0.975, the placebo within 5% with a
  spread within 1.2, and the same sign of mean z in both chronological halves
  and in up and down markets. Every component is served (`gates`).
- `futile`: at least 60 effective units and a futility e-value of at least 20.
  Otherwise `accruing`.

A sleeve is never called skilled before `established`.

### Power

Synthetic (`internal/scorecard/power_test.go`, 200 paths over 20 years, run
2026-10-19). Times are lower bounds: the consistency gates are left out.

| True score | Names a week (pool) | Established, median / 80th | Established | Futile |
|---|---|---|---|---|
| 0 | 6 (30) | none | 2% | 71% |
| 0.05 | 6 (30) | none | 40% | 3% |
| 0.05 | 12 (60) | 16.3 y / none | 59% | 3% |
| 0.10 | 6 (6) | 7.2 y / 12.9 y | 94% | 0% |
| 0.10 | 6 (30) | 5.3 y / 9.7 y | 98% | 0% |
| 0.10 | 12 (60) | 3.9 y / 7.0 y | 99% | 0% |

The gate of 2026-10-14 established a true 0.10 on about a quarter of paths and
killed it on up to a quarter. Telling a true 0.05 from zero needs about 4,000
effective units; only breadth changes that.

### Deprecations

The keys of 2026-10-14 (`clusters`, `mean_z`, `p_ic_above_*`,
`clusters_to_establish`, `gates.clusters`, per-horizon `slippage_bp`) are still
served beside the new ones. They were to go one release after v3.24.

## Surfaces

`scorecard.read` serves the publication the worker saved; readers never compute
a score. Without a Flex query configured the read is `unavailable`
(`flex_configuration_required`). The worker runs after start, every two hours
and after every Edge rebuild pass (`kickScorecardRebuild`).
