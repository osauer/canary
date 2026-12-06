# Market tape and rally quality

The market tape is the daemon's daily record of completed US sessions: index
prices, QQQ volume, S&P 500 participation and a fixed basket of leaders, each
with a plain reading (`canary market tape`, `canary_market_tape`, GET
`/api/market-tape`). Read this before changing `internal/daemon/market_tape*.go`
or `internal/breadth/spx`.

State, checked against the code 2026-12-06 10:07 CET: the observed tape,
participation, the leader collection and the permanent archive are built. Stage
3, the forecast evaluation, is not built and no scorecard is designed. The tape
is observation only: it has no order, portfolio, risk-policy, freeze or alert
authority, and every archived observation is `decision_eligible=false`.

## The open question

Can weakening participation and volume pressure tell a durable rally from a
bounce likely to retrace within one to three sessions, soon enough to help? The
tape does not answer it. A chart that explains last week is not evidence of
forecasting skill.

Stage 3, if built:

- Freeze event definitions and thresholds before evaluating.
- Compare with a price-only baseline, out of sample in time order, with an
  untouched test period and overlapping outcome windows purged.
- Count false warnings, missed upside and costs. Add each input alone.
- A negative result stops the forecasting work and keeps the descriptive tape.
- The scorecard's decision time, thresholds and actions are a joint design task
  with the owner. Nothing here implies an alert threshold or a trading rule.

## Contract

- Only completed sessions on the official calendar are shown, each acquired
  after its close plus the 15-minute settle window.
- A missing value stays missing: no carry-forward, zero fill or interpolation. A
  missing component never hides another.
- Zero coverage is unavailable, not zero participation. Each measure discloses
  its denominator. Missing participation never reads as bearish.
- QQQ volume is ETF volume, not total-market or signed flow. Index volume is not
  used.
- Source timestamps are acquisition times, not the time a value was first
  publicly available.
- Each breadth revision records the membership used. Today's members are never
  assumed to be the past universe, and no backfill may pass as information known
  at the time.
- Adapters format and plot. They never infer a posture or compute a forecast.

Each session carries one daemon-generated `reading`. The CLI shows five sessions
and three measures by default; the rest is in `--json`.

## Leaders

The basket is fixed at 11 share lines of 10 companies, method
`spy-leaders-2026-09-23-v1` (`market_tape_leaders.go`), with no automatic
reranking or expansion. Company measures use one fixed representative line per
company and no substitute when it is missing.

## Collection and archive

- Nothing is manual. The daemon catches up at start and checks from the close
  plus 15 minutes to the close plus 3 hours. It collects only while it runs.
- A capture with fewer measured legs than the latest never replaces it.
- Each session has a current projection and immutable versions in `daemon.db`.
  The first version is never overwritten; a correction appends. There is no
  expiry.
- A session captured before the next official open is labelled
  `before_next_open`. Anything later is reconstructed and cannot backdate the
  original.

## History and follow-ups

`canary market tape --history [--before YYYY-MM-DD]` shows saved observations
with the S&P 500's change one, three and five official sessions later, from
`daemon.db` alone.

- An unfinished target is `pending`; a finished one with missing prices is
  `unavailable` or `partial`. Zero is a measured zero.
- Follow-ups are recomputed from the latest archived closes and can change after
  a correction.
- A follow-up is not a return a trader could have captured: the anchor close
  precedes the observation, and costs are excluded. A future scorecard must use
  only the versions available at its decision time.
