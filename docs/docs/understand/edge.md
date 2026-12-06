# Canary Edge

Updated: 2026-12-06 10:16 CET

Edge is a look back at what your broker statements show. It answers three
questions and keeps them apart:

- What did the account make after deposits and withdrawals?
- For each position change, what did the price do afterwards, compared with
  leaving the position unchanged?
- What did the broker report for your option trades?

Run `canary edge`, call `canary_edge`, or open the Edge tab in the app. No
setup beyond [broker reporting](../start/reporting.md) is needed. Edge reviews
up to 365 days of statements and returns at most three findings. The daemon
calculates every figure; an AI client can explain the result and cannot
change its arithmetic.

Edge describes price outcomes. It does not grade you, recommend a trade or
claim that a decision caused an outcome. For a running ledger that scores
each position change against the market and its sector, per sleeve, use
[`canary scorecard`](../reference/cli.md#canary-scorecard).

## Account P/L

```text
ending equity - starting equity - statement-confirmed external flows
```

The window is 90 or 365 statement days. Equity and flows come from IBKR Flex
statements. When the boundary date has no equity row, Edge shows the dates it
used. This figure includes everything that reached equity: dividends,
financing, borrow costs, option results and market movement. A missing amount
or currency conversion stays missing and is never zero.

## Decision price impact

For an entry, add, trim or exit, Edge compares the execution with one fixed
alternative: the position as it was before the trade.

```text
signed quantity change x multiplier x
(horizon close - execution VWAP) x horizon FX
- direct trade costs in base currency
```

The horizons are the 1st, 5th and 20th daily close after the execution
session. A flip from long to short is split into an exit and a new entry.

How to read it:

- **It is not P/L.** It leaves out dividends, financing, borrow and
  everything outside that one price path.
- **A negative figure is not a mistake.** An exit followed by a rebound has
  negative impact and may still have been sound risk management.
- **Columns for different horizons hold different trades**, because later
  horizons run out of closes. To compare horizons, use the matched comparison
  (1 against 5, 1 against 20 sessions), which uses only decisions scored at
  both.
- **Totals are observed sums**, not evidence of skill. The review shows how
  much of the total comes from the largest single date and contract, so a
  cluster of trades in one market move cannot pass as a pattern.
- Each scored interval shows what SPY, QQQ, DIA and VIX did over the same
  days. That is context and changes no figure.

Edge picks the longest of 20, 5 and 1 sessions that has at least three clean
observations, one action occurring at least three times, and at least 25% of
eligible changes scored. If none qualifies, it shows the best-covered horizon
without a headline. `--horizon` selects a horizon and does not bypass these
gates.

A headline also needs an absolute total of 0.10% of starting equity and an
absolute median of 0.02%. A ranked finding needs a decision notional of
0.25% of starting equity and an impact of 0.02%. These are display filters.

## Coverage is part of the result

Every result says how many changes were found, how many were eligible and
how many were scored at each horizon. A percentage is withheld unless every
eligible amount is known. A decision that could not be scored carries a
reason:

- `missing_horizon`: the horizon close does not exist yet.
- `intervening_change`: a transfer, or an option lifecycle event without a
  trade row, touched the contract before the horizon. A later trade in the
  same contract does not exclude a decision.
- `corporate_action`, `unsupported_asset`, `missing_fx` (the conversion must
  be at most seven days old), `market_data_unavailable`,
  `query_field_missing`.
- `position_path_unbalanced`: replayed quantities do not match the
  statement's positions, so the contract is withheld.
- `session_calendar_unavailable`: an option not listed on a US exchange.
  Edge has no session calendar for it.

A statement without a Trades section is reported as `absent`. That is not
evidence that the account did not trade.

## Verdicts and grades

**A stock or ETF decision** carries a verdict: `helped`, `hurt` or
`no_difference`. It rests on one measure, decision price impact after costs
at five sessions. A move within the decision's own costs is `no_difference`.
Without a five-session figure the verdict is `none` with the reason; no other
horizon stands in. Verdict money is per decision and is never totalled.

**An option position** is graded once, when it closes, by the sign of the
broker's realized result for all its executions with costs: `made_money`,
`lost_money` or `flat`. A position closed by exercise or assignment has no
grade, because the value moved into the stock. An option decision carries no
verdict (`graded_by_position`).

**What an option's price did after a sale grades nothing.** Judged by it, the
sale of a profitable position reads as a mistake whenever the contract rose
afterwards. The 1, 5 and 20-session figures of an option decision are price
readings only.

Each option decision also states one fact about its fill, as `result_pct`:
a buy against the average price the position was closed at, a sale against
the position's average entry. `canary edge --details` prints it as a
sentence.

## Options: what the broker reported

An option's close comes from the broker, never from a model: the statement's
mark while you held the contract, and IBKR's closing bid/ask midpoint after
it left the account. The score names which (`close_source`). A midpoint is a
quote, not a trade. A contract that expired before Canary first read it has
no later close, and a horizon without a close has no figure.

Edge keeps three scopes apart and never adds them:

- **Activity** counts executions as opening, closing, mixed or unknown, plus
  unmatched exercise, assignment and expiry events.
- **Realized episodes** use only broker-reported realized P/L. Executions
  share an episode only when they carry the same IBKR order on the same day.
- **Latest open snapshot** lists open option positions from the latest
  statement, with unrealized P/L.

**Completed positions** are contracts that went from flat to open and back to
flat inside the window; `closed_by` is `trade`, `expiry`, `exercise` or
`assignment`. They are a subset of realized activity, not another amount.
Their count is not a win rate, and they are single contracts, not multi-leg
strategies. A position opened before the window, or with a transfer or
corporate action in its history, is not counted as completed.

Edge does not infer intent, strategy names, holding period or return on
risk. A mixed opening-and-closing order is `mixed`, not a roll.

Each list returns 20 rows; counts and subtotals always describe every row.
`--option-offset` and `--option-limit` page, `--all-options --json` returns
everything, and `--option option_…` shows the evidence behind one row.

## Forward tests

A pattern found by looking back can be fitted to what already happened.
Edge therefore registers a small set of rules before the trades they will be
read on. `forward_tests` in `canary edge --json` lists each rule with its
text, a hash of that text and `registered_at`.

- Only a decision executed after `registered_at` counts toward a rule.
- The registration is never rewritten. A rule whose text changes in a later
  release is registered again with a new date.
- **Canary counts the tests and does not answer them.** No verdict, grade,
  warning or order depends on them. A test whose count is complete reads
  `Full` and says no more.
- An option traded in a multi-leg order is left out. Legs placed as separate
  orders are not recognised as a spread.
- Trades are counted from the last 365 days only, so a test that needs more
  than a year of trades cannot fill, and says so.
- Two tests sort trades by a fact Canary does not work out: premium at risk
  at the prior statement, and the underlying's move in expected moves. Their
  trades read "not sorted yet".
- If the registry cannot be read, `forward_tests` is empty and
  `forward_tests_unavailable` says why. That is not "no rule registered".

`canary edge tests` shows each test as a question, what it counts and how far
the count is (`22 of 80`). Name a test or add `--all` for its full rule.

At each US close Canary records the Regime stage and the premium budget's act
level, because neither can be reconstructed later. A session in which the
daemon had no complete Regime result between the close and midnight New York
has no record, and none is worked out afterwards. A decision's detail
(`--change`) shows the records for its session and the one before, or
`missing: not_recorded`.

## Long-option exit replay

`canary edge replay` keeps your actual option buys and replaces your exits
with a rule set. It is read-only.

- **Set A**: what you did.
- **Set B**: today's rules: the Rulebook loss line, the in-the-money expiry
  close, and the protection policy's option profit trail.
- **Set C**: the loss line and expiry close, a sale that recovers a buy's
  cost after the policy's harvest gain, and a trim to the Rulebook's name
  cap.
- **Set D**: the loss line and expiry close, and an exit when the underlying
  closes more than the policy's multiple of its 20-session average true range
  below its high since the buy.

How to read it:

- Rules are evaluated once per statement day at the recorded closing mark. A
  rule exit sells at that mark less the median half-spread of your own option
  fills and your average commission.
- A day without a recorded mark cannot be tested: the contracts keep your
  actual outcome from then on. A separate modelled run fills such days with
  Black-Scholes and says so on every row.
- An underlying without daily history for the days held is left out of every
  set, yours included. The result is marked incomplete and names it.
- Each run shows the peak value it held against that day's NLV. A set that
  needs more capital than the book had shows there.
- Long puts on a hedge symbol and short options are excluded and counted.
- Set A is reconciled to the broker's cash flows. "Does not reconcile" names
  the contracts concerned.

`--rules` selects sets and single rules; `--from` and `--to` set the window.

## Protection links

Where a statement execution matches a local execution record and one earlier
Canary protection proposal on execution, contract, account, mode, order and
preview identities, Edge names the protection category. Symbol or timing
similarity never creates a link. A link shows where the order came from, not
that the protection worked.

## Stock lending income

Under account P/L, **Lending income earned** lists the net fees the broker
reported for lending your shares, latest first, with the earning date, loan
quantity, net rate and collateral.

- **Do not add these fees to account P/L.** Whether they are paid, and
  whether equity already includes them, is not established.
- Collateral carries a repayment obligation. It is neither income nor cash
  the sweep can use.
- A position shows a loan badge only when the statement's contract and
  quantity match the current holding. No badge does not prove that no shares
  are lent.
- When a currency conversion is missing the native amount stays visible and
  the total is labelled partial.

```sh
canary lending fees --json
canary lending fees --con-id 900901 --limit 25 --json
```

The contract id is fictional. Reads use retained statements and start no
download. The statement sections to add are in
[Set up broker reporting](../start/reporting.md#optional-stock-lending).

## Lending and short-interest research

These commands read public and broker files for research. None enrolls
shares, changes a watchlist or places an order.

```sh
canary lending rates --symbols AAA,BBB --json
canary lending screen --min-rate 50 --limit 25 --json
canary lending market --symbols AAA,BBB --json
canary short-interest screen --listed-only --sort-by days_to_cover --limit 50 --json
```

The symbols are fictional. Flags are in the
[CLI reference](../reference/cli.md#canary-lending).

- **A borrower fee is not your lending yield.** It is what short sellers pay.
  Your income depends on the lender rate, the revenue share and the time
  actually on loan.
- A missing fee is unknown, not zero. A fee file that is old or failed to
  refresh is never ranked as current.
- The fee file covers US stocks by symbol. It does not establish the exact
  contract, its liquidity or whether your shares are eligible.
- `high_dates` counts distinct days at or above `--min-rate` within seven
  days. The history starts when your install first saw the name.
- Price and liquidity fields fill in the background. Read `coverage`
  (`covered`, `pending`, `unavailable`) before trusting an empty or short
  screen.
- **Short interest** is FINRA's twice-monthly report. The settlement date is
  the position date. A report is marked stale when its settlement date is
  older than 35 days or the last fetch older than 48 hours. Short interest as
  a share of float is not reported, because Canary has no dated float data.
  Published days to cover has a floor of 1.00.

## States and where to read

| State | Meaning |
|---|---|
| `action_required` | Flex reporting is not configured or its query is incomplete. |
| `backfilling` | The first year of statements or a price series is still loading. |
| `current` | The result matches the retained statements. |
| `degraded` | A last-good result exists; evidence changed or part of a refresh failed. |
| `insufficient_evidence` | The one-year statement returned no Trades section. If you traded, select Trades at execution detail in the Flex query. |
| `unavailable` | No result can be served for this account. |

`canary edge` prints the summary, `--details` the full review, `--json` the
typed result. The fields Canary reads from Flex are in the
[Flex query reference](../reference/edge-flex.md). No Edge read exposes a
trading control.
