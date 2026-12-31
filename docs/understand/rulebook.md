# The rulebook

Updated: 2026-12-06 11:15 CET

`canary rules` (`canary_rules`) evaluates 20 portfolio-discipline checks
every minute against limits in `~/.config/ibkr/policies/rulebook-policy.toml`
(baseline `rulebook-v5`; defaults remain `unreviewed` until you edit the file).
Percentages are shares of net liquidation value (NLV) unless noted. Verdicts
are advisory except on the two order gates under
[Limits that refuse or hold orders](#limits-that-refuse-or-hold-orders).

## The twenty rules

| # | Rule | Measure and baseline thresholds | Default mode |
|---|---|---|---|
| 1 | Worst-case loss on one issuer | Maximum loss across all netted legs at zero, each strike, current spot and +100% (`takeover_gap_pct`). Watch `30%`, act `40%` (`20%`/`30%` if > 3 days to exit at 20% of 20-day volume). Long options count as protection only when expiring >= 14 days out and after the issuer's known provider next earnings date (including unconfirmed Wall Street Horizon dates, excluding SEC expected windows; unknown dates withhold hedge credit rather than marking rule 1 `unknown`; non-reporting contracts, index options and held ETFs require >= 14 days only). Short stock and uncovered short calls flag unbounded. | Alert |
| 2 | Single-position option premium | Long option position at `max(cost, current value)` (vertical debit spreads at max spread loss). | Track |
| 3 | Total option premium budget | Sum of rule 2 across all long options (including portfolio protection, whose share is noted). Watch: calm `25%`, early warning `20%`, confirmed stress `15%`; act: `35%` in every regime. Index puts count as protection up to 2x the widest hedge band. Skipped with no long options. | Alert |
| 4 | Option time value at risk | Paid extrinsic time value (portfolio protection judged by rules 2 and 12). | Alert |
| 5 | Options nearing expiry | Long options <= 14 days to expiry (DTE, watch) or <= 7 DTE (act); deep in-the-money and protection listed separately. | Alert |
| 6 | Earnings timing | Out-of-the-money long option expiring before next earnings date. | Track |
| 7 | Short options through earnings | Short options expiring on/after next earnings date (with short-put assignment notional). | Alert |
| 8 | Position size near earnings | Issuer >= rule 1 watch within 3 sessions of earnings. | Track |
| 9 | Holding down on up market | Held stock falling while `SPY` rises during regular US hours. | Off |
| 10 | Large daily winner | Large holding exceeding its daily gain threshold. | Off |
| 11 | Green day with open `act` risks | Positive account day while any rule stands at `act`. | Off |
| 12 | Index protection size | Short delta of `hedge_symbols` puts (`SPY`, `SPX`, `SPXW`, `QQQ`, `IWM` default) vs gross long exposure against regime-dependent bands (`0%` watches as `unhedged`; > 2x band top acts and counts excess as directional short). Skipped without a long book. | Alert |
| 13 | Long option loss limit | Unrealised loss vs premium paid per long option line. | Alert |
| 14 | Foreign-currency exposure | Non-base-currency exposure. | Track |
| 15 | Net market exposure | Signed stock-equivalent exposure (protection included). Watch/act: calm `100%`/`150%`, early warning `100%`/`130%`, confirmed stress `75%`/`100%`. | Track |
| 16 | Single-issuer delta swing | Cost of a 10% issuer move (`30%` watch; watch-only). | Track |
| 17 | Declared cluster drawdown | Simultaneous 30% drop across a user-declared `issuer_groups`/cluster (`15%` watch; watch-only; skipped until declared). | Track |
| 18 | Issuer loss vs risk capital | Rule 1 loss vs effective risk capital (`100%` watch; watch-only; `unknown` until `[capital]` is configured). | Alert |
| 19 | Margin headroom | Interactive Brokers (IBKR) excess liquidity (or lower look-ahead excess liquidity): watch `< 30%`, act `< 15%` (`unknown` if missing). | Alert |
| 20 | Option premium near earnings | Any long option premium on a held name within 3 sessions of earnings (`unknown`, never `pass`, when the next earnings date is missing, stale, withdrawn or past; `watch` inside an expected window). | Alert |

`alert` rows can raise alerts, `track` rows display without alerting, and `off`
rows skip evaluation. Rules 16-18 are watch-only and never drive trims. Rules
3, 4, 12 and 15 select thresholds from the active Regime stage (`regime_set`,
defaulting to calm if unobserved).

## Advisory verdicts

Breaches warn (`rule_*` on order previews) and raise alerts without blocking
order submission, so heuristic thresholds cannot trap a defensive trade
(`features.rulebook.enabled=false` disables rulebook evaluation). A clean
`canary rules` run is never submit authority.

Three breaches attach advisory `sell_only` warnings to risk-increasing
previews (closes/reductions never warn):
- Rule 3 (`rule_cash_sell_only`): warns option-premium-adding buys.
- Rule 15 (`rule_net_exposure`): warns opens/adds pushing net exposure further
  in the breached direction.
- Rule 19 (`rule_margin_headroom`): warns all buys and short-increasing sales.

## Limits that refuse or hold orders

Two execution gates enforce rulebook thresholds directly:

- Option buys under `[mandate]`: refused with `mandate_premium` when an option
  purchase (counting working buys and unresolved sends; spreads at max loss;
  excluding `hedge_symbols` puts and protective puts covering held shares)
  pushes single-underlying premium past `option_name_act_pct` (`15%` default)
  or total book premium past rule 3's `act` threshold. A timed
  `mandate.vol_target_pct` override lifts both caps for owner orders
  ([Bounded exceptions](risk-policy.md#bounded-exceptions); additional
  non-rulebook mandate blocks are in [Mandate](concepts.md#mandate)).
- Stock additions (`canary add`, plus all long-increasing stock buys when
  `[position_add] admission_contract = "stock-entry-v1"` is set): post-trade
  book state is checked against rules 1, 12, 15 (if moving net exposure further
  from zero), 16, 17, 18 and 19 (rules 8 and 14 warn only). Unmeasurable inputs
  or an unreviewed/broken `rulebook-policy.toml` hold the purchase; `plan --max`
  sizes below `watch`, while exact `--quantity` previews at `watch`/`act`
  require explicit confirmation ([Opening or adding stock](risk-policy.md#opening-or-adding-stock)).

## One measure each

Rule 1 owns single-issuer concentration (combining share classes/ADRs declared
under `issuer_groups`; index/cross-underlying options grant no offset), rule 15
owns net exposure, and rule 19 owns margin headroom. Stress and
`risk_reduction` proposals (which trim from rule 1 `act` back to `watch`) reuse
those exact definitions rather than maintaining separate thresholds.

## Expected earnings dates

When neither Wall Street Horizon nor Nasdaq supplies a future earnings date for
a NYSE or Nasdaq issuer filing domestic SEC reports, Canary estimates a window
around last year's same-quarter SEC filing date plus 52 weeks (10 trading
sessions before to `max(10 sessions after, statutory filing deadline)` until
filed):

- Rules 6, 7, 8 and 20 report `watch` inside that window (noting if historical
  dates vary) and `unknown` outside it; an estimated window never yields `pass`
  or `act` and never qualifies a long option as an earnings hedge in rule 1.
- Foreign private issuers, non-US listings and names lacking prior-year filings
  have no estimate (`unknown`), and any published announcement immediately
  supersedes the estimate (`canary data health`).

## Missing inputs and limit configuration

Rows evaluate to `pass`, `info`, `watch`, `act`, `unknown` (missing/untrusted
input) or `not_evaluated` (out of scope, e.g. tape rules off-hours or earnings
on ETFs); partial data can prove a lower-bound breach but never a `pass`.
Thresholds trigger inclusively (`>=`) except rule 19 (`<`) and rule 12
(inclusive `[min, max]` band edges pass). Inspect `input_health` first; `canary rules` hides `pass` rows
unless `--all` is passed (`--symbol` filters one underlying).

Update thresholds from an interactive human terminal (rejected from agents,
pipes and cron; hand edits require bumping `policy_version`):

```sh
canary rules policy
canary rules policy set regime_confirmed.premium_budget_watch_pct=12
canary rules policy set modes.net_exposure=alert
canary rules policy set issuer_groups.NAME=AAA,AAB
canary rules policy reset [KEY | --all]
```

Status transitions (up to 500 rows, default 7 days / 50 rows) are queryable
with policy provenance via `canary rules history [--rule ID] [--since YYYY-MM-DD] [--json]`.
