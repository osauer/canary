# Canary Edge

Updated: 2026-12-06 10:16 CET

Canary Edge reviews up to 365 days of retained Interactive Brokers (IBKR)
Activity Flex statements ([broker reporting](../start/reporting.md)) through
`canary edge`, `canary_edge` or the paired app's Edge view, returning at most
three ranked findings. The daemon computes every figure deterministically; Edge
describes past price paths without grading skill, forecasting returns or
recommending trades (for sleeve-level benchmark scoring, see
[`canary scorecard`](../reference/cli.md#canary-scorecard)).

## Account P/L

Over a 90- or 365-day statement window, Edge computes broker-truth equity
change net of external capital flows:

```text
ending equity - starting equity - statement-confirmed external flows
```

When a boundary date has no statement row, Edge prints the exact dates used.
Account P/L includes dividends, financing, borrow fees, option outcomes and
market movement; missing values or FX rates stay missing, never zero.

## Decision price impact

Each stock or ETF entry, add, trim or exit (long/short flips split into an exit
plus an entry) is compared against holding the prior position unchanged at the
1st, 5th and 20th session closes after execution:

```text
signed quantity change x multiplier x
(horizon close - execution VWAP) x horizon FX
- direct trade costs in base currency
```

- Not account P/L: omits dividends, financing, borrow costs and subsequent
  trades. A negative post-exit markout after a risk trim is not evidence of a
  bad decision.
- Horizon columns cover different trade counts as recent trades await later
  closes; compare horizons using matched pairs (`1 vs 5`, `1 vs 20`).
- Totals report largest single-date and single-contract concentration alongside
  `SPY`, `QQQ`, `DIA` and `VIX` context over each interval.

Headlines select the longest of `20`, `5` or `1` sessions having >= 3 clean
observations, >= 3 occurrences of one action, >= 25% of eligible changes
scored, absolute total >= 0.10% of starting equity and absolute median >= 0.02%
(ranked findings require notional >= 0.25% of starting equity and impact >=
0.02%; `--horizon` selects a horizon without bypassing coverage gates).

## Coverage is part of the result

Every response reports detected, eligible and scored counts per horizon,
withholding percentages whenever an eligible amount is unknown. Unscored
decisions carry explicit exclusion codes: `missing_horizon`,
`intervening_change` (transfers or non-trade option lifecycle events prior to
the horizon; subsequent trades do not exclude a decision), `corporate_action`,
`unsupported_asset`, `missing_fx` (FX older than 7 days),
`market_data_unavailable`, `query_field_missing`, `position_path_unbalanced`
(replayed quantities disagree with statement positions), or
`session_calendar_unavailable` (non-US-listed options). Missing `Trades`
sections report `absent`, never zero activity.

## Verdicts and grades

- Stock or ETF decisions carry a 5-session net-of-cost verdict (`helped`,
  `hurt`, `no_difference` when within direct trade costs, or `none` with reason
  if 5-session data is unavailable); verdict amounts are never summed.
- Option positions are graded once at close from broker-reported realised P&L
  net of costs (`made_money`, `lost_money`, `flat`; positions closed via
  exercise or assignment carry no grade because value transferred into shares).
  Individual option fills carry `graded_by_position`, post-sale 1/5/20-session
  price readings without grading, and `result_pct` (buys vs average exit price;
  sales vs average entry price, rendered in `canary edge --details`).

## Options: what the broker reported

Option closes use statement marks while held and IBKR closing bid/ask midpoints
after exit (`close_source`; expired contracts never observed live have no post-exit
close). Edge keeps three scopes separate and never sums across them:

- Activity: opening, closing, `mixed` (never inferred as a roll) or unknown
  executions, plus unmatched exercises, assignments and expirations.
- Realised episodes: broker-reported realised P&L grouped only across
  same-day fills sharing one IBKR order ID.
- Latest open snapshot: open option lines from the newest statement with
  unrealised P&L.

Completed positions (flat -> open -> flat within the window via `trade`,
`expiry`, `exercise` or `assignment`, without prior-window opens, transfers or
corporate actions) are single-contract subsets of realised activity, not
strategy groups or win rates. Lists return 20 rows by default while counts
cover all rows (`--option-offset`, `--option-limit`, `--all-options --json`,
`--option option_...`).

## Forward tests

To prevent look-back overfitting, `forward_tests` in `canary edge --json`
(`canary edge tests [--all | ID]`) tracks pre-registered rule hashes counting
only single-leg decisions executed after `registered_at` within the 365-day
window:

- Rule edits register a new hash and timestamp rather than rewriting history.
- Canary tallies progress (`22 of 80`, or `Full`) without drawing verdicts or
  driving orders; two buckets requiring prior-statement premium-at-risk or
  expected-move multiples remain `not sorted yet`, and unreadable registries
  report `forward_tests_unavailable`.
- At each US close, Canary records the live Regime stage and rulebook premium
  budget act level (reporting `missing: not_recorded` under `--change` if the
  daemon was offline between close and midnight New York).

## Long-option exit replay

`canary edge replay [--rules ...] [--from ...] [--to ...]` replays actual
long-option entries (excluding hedge-symbol puts and short options) under four
read-only daily-mark exit sets, deducting your median option fill half-spread
and mean commission:

- Set A: actual broker exits (reconciled to statement cash flows; discrepancies
  name the contracts).
- Set B: current rules (Rulebook loss limit, in-the-money near-expiry close and
  protection-policy option profit trail).
- Set C: loss limit, expiry close, cost-recovery harvest after policy gain, and
  trim to Rulebook single-name cap.
- Set D: loss limit, expiry close, and underlying trailing close below high by
  the policy's 20-session ATR multiple.

Days missing statement marks keep actual outcomes (with a separate labelled
Black-Scholes modelled run alongside). Underlyings lacking daily bars are
excluded across all sets and flagged incomplete, and each set reports peak
held value against daily net liquidation value (NLV).

## Protection links

Statement fills link to a Canary protection category only when execution,
contract, account, mode, order and preview IDs match a local execution and
proposal record (never by symbol or timestamp proximity).

## Stock lending income

From retained statement sections
([Set up broker reporting](../start/reporting.md#sections-to-include)), Edge
and `canary lending fees` (`canary_lending_fees`) list net customer stock-loan
fees, dates, quantities, net rates and collateral without starting network
fetches:

```sh
canary lending fees --json
canary lending fees --con-id 900901 --limit 25 --json
```

- Never add lending fees to Account P/L (broker payout timing and NAV inclusion
  are not independently proven), and never treat loan collateral as usable
  cash.
- Position loan badges appear only when statement contract and quantity match
  current holdings; missing FX rates leave native fees visible and mark totals
  partial.

## Lending and short-interest research

Read-only borrow and US Financial Industry Regulatory Authority (FINRA)
short-interest commands ([CLI reference](../reference/cli.md#canary-lending))
enrol no shares and touch no watchlist or order path:

```sh
canary lending rates --symbols AAA,BBB --json
canary lending screen --min-rate 50 --limit 25 --json
canary lending market --symbols AAA,BBB --json
canary short-interest screen --listed-only --sort-by days_to_cover --limit 50 --json
```

- IBKR's US short-stock file quotes borrower fees (not lender payout yield),
  keeps missing or stale fees unknown rather than zero, counts distinct elevated
  days over 7 days in `high_dates` from first local observation, and populates
  price/liquidity asynchronously (`coverage`: `covered`, `pending`,
  `unavailable`).
- FINRA twice-monthly short-interest reports date to settlement, mark reports
  stale past 35 days (or fetches past 48 hours), omit float percentages (no
  dated float feed), and floor days-to-cover at `1.00`.

## States and where to read

| State | Meaning |
|---|---|
| `action_required` | Flex reporting unconfigured or missing required schema fields. |
| `backfilling` | Initial 365-day statement or price-history backfill in progress. |
| `current` | Output matches retained statements. |
| `degraded` | Serving last-good output after a partial refresh failure or evidence shift. |
| `insufficient_evidence` | 365-day statement lacks `Trades` (`Executions` detail required if the account traded). |
| `unavailable` | No Edge snapshot can be served for this account. |

Use `canary edge` (summary), `--details` (full review) or `--json`
([Flex query reference](../reference/edge-flex.md)).
