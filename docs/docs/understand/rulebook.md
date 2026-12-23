# The rulebook

Updated: 2026-12-06 11:15 CET

`canary rules` evaluates twenty discipline checks against the book you hold,
with limits you set, and reports which are breached. The verdicts are
advisory. A few of the same numbers also act as order limits; those are under
[Limits that refuse or hold orders](#limits-that-refuse-or-hold-orders).
Percentages are shares of NLV unless stated. Defaults are Canary's baseline
policy `rulebook-v5`; a default is not a limit you approved.

## The twenty rules

| # | Rule | What it measures | Default mode |
|---|---|---|---|
| 1 | Worst-case loss on one issuer | The most one issuer can lose at any price, every leg netted from current marks. Watch 30%, act 40%. An issuer that takes more than three days to exit at 20% of its 20-day volume uses 20% and 30%. A long option counts as protection only if it expires after the issuer's next earnings and at least 14 days out. Short stock and uncovered short calls are sized at a 100% rise and flagged unbounded. | Alert |
| 2 | Premium at risk in one option position | Each long option position at the higher of the price paid and its value, so a losing position frees no room. A bought option with a sold option of the same kind, expiry and class further out of the money counts as a spread, at what the pair can lose. | Track |
| 3 | Premium budget | Rule 2's measure summed over every long option, portfolio protection included; the row's notes name protection's share. Watch is the budget for new buying: calm 25%, early warning 20%, confirmed stress 15%. Act is 35% in every regime, so a rise in volatility alone never forces a sale. An index put counts as protection while its short delta is within twice the widest protection band of the long book. Not evaluated without a long option. | Alert |
| 4 | Option time value at risk | Paid option time value. Portfolio protection is judged by rules 2 and 12 instead. | Alert |
| 5 | Options nearing expiry | Long options with 14 days or fewer left; act at 7 or fewer. Deep in-the-money positions and protection are listed apart. | Alert |
| 6 | Earnings timing | Whether an out-of-the-money long option expires before the next earnings date. A timing fact only. | Track |
| 7 | Short options held through earnings | Short options open through the next earnings date, with assignment exposure for short puts. | Alert |
| 8 | Position size near earnings | An issuer at or above rule 1's watch level within three sessions of earnings. | Track |
| 9 | Holding falls while the market rises | A held stock falling while SPY rises in the regular session. | Off |
| 10 | Large winner today | A large holding above its daily gain level. | Off |
| 11 | Positive day with urgent risks open | A positive account day while an act-level row is open. | Off |
| 12 | Index protection size | Short delta of portfolio protection as a share of gross long exposure, against a band that depends on the regime. No protection on a long book reads 0% and watches as `unhedged`; below the band is a watch. Act above twice the band's top; puts beyond that count as directional shorts. Not evaluated without a long book. | Alert |
| 13 | Long option loss limit | Loss on premium paid, per long option position. | Alert |
| 14 | Foreign-currency exposure | Exposure outside the base currency. | Track |
| 15 | Net market exposure | The book's signed stock-equivalent exposure, protection included. Watch and act: calm 100% and 150%, early warning 100% and 130%, confirmed stress 75% and 100%. | Track |
| 16 | Delta swing on one issuer | One issuer's dollar delta: what a 10% move costs. Watch 30%. Never acts. | Track |
| 17 | Cluster falling together | Every issuer in a cluster you declare falls 30% together. Watch when the cluster loses 15%. Never acts. Not evaluated until you declare a cluster. | Track |
| 18 | Issuer loss against risk capital | Rule 1's loss against effective risk capital. Watch at 100% of it. Never acts. Unknown until the risk policy carries the capital numbers. | Alert |
| 19 | Margin headroom | The broker's excess liquidity, or its look-ahead figure when that is lower. It reads downward: watch below 30%, act below 15%, and a reading exactly at a level passes. Unknown without excess liquidity or NLV. | Alert |
| 20 | Premium at risk near earnings | Any long option premium on a held name within three sessions of its earnings date. Unknown, never pass, when the date is unknown, old, withdrawn or past with no next date; watch while an expected date is near. | Alert |

Modes: `alert` rules can raise alerts, `track` rules are shown without
alerting, `off` rules are not evaluated. Rules 16 to 18 only watch: they
never count toward act totals and never drive a trim.

**Portfolio protection** is a long put on an index listed under
`hedge_symbols` in the rulebook policy (SPY, SPX, SPXW, QQQ and IWM by
default). Rules 1, 2, 5, 12 and 13 read such a put as protection for the book.

**Regime sets.** Rules 3, 4, 12 and 15 take their thresholds from the regime
stage, and each row names the set it used in `regime_set`. A stage never
observed uses the calm set.

## Advisory verdicts

A row at watch or act is a flag. It can raise an alert, and an order preview
may carry a matching `rule_*` warning, but the verdict does not change
whether an order can be submitted. A hard block on a heuristic would stop a
correct trade at the worst moment. `features.rulebook.enabled=false` removes
the verdicts and their warnings.

A clean run means twenty checks did not fire on the book as the daemon last
saw it. It is not permission to trade.

### Held orders

Three rules add a warning to order previews. The warning is advisory: the
preview shows it and the order can still be sent.

- **Rule 3** at watch or act warns a buy that adds option premium
  (`rule_cash_sell_only`).
- **Rule 15** at watch or act warns an opening or adding order that pushes
  net exposure further to the side it flags (`rule_net_exposure`). On a
  net-short book a stock bought brings it back and passes; a put bought is
  warned.
- **Rule 19** at watch or act warns every buy and every sale that opens or
  adds to a short (`rule_margin_headroom`).

A close or reduce is never warned. While rule 3 or 15 warns, the result
carries `sell_only: {active: true, rules: [...]}` and `canary rules` prints a
`holds` line; both are the output's names for this warning.

## Limits that refuse or hold orders

Two order paths read the rulebook policy's numbers as limits.

- **Option buys.** While the risk policy has a `[mandate]` table, an option
  buy is refused with `mandate_premium` when it would take the premium at
  risk on its underlying past `option_name_act_pct` (15% by default), or the
  book's past rule 3's act level. Premium of pending buy orders counts, and an
  uncertain send or unresolved fill keeps that capacity unavailable. Spreads count at what the pair can lose and
  protection puts are left out. A put bought to protect shares you hold
  passes. A one-shot override of `mandate.vol_target_pct` lifts both limits
  for your own orders until it expires
  ([Bounded exceptions](risk-policy.md#bounded-exceptions)). The mandate
  refuses an option buy on three further grounds that no rulebook number
  sets ([Mandate](concepts.md#mandate)).
- **Stock additions.** `canary add` reads rules 1, 12, 15, 16, 17, 18 and 19
  on the book as it would stand after the purchase. With
  `[position_add] admission_contract = "stock-entry-v1"` in the risk policy,
  every stock buy that increases a long position does the same. A row that
  cannot be measured holds the purchase. `canary add plan --max` stops below
  watch; an exact quantity at watch or act carries a warning you confirm at
  the preview. Rule 15 counts only when the purchase leaves net exposure
  further from zero. Rules 8 and 14 are read too and only warn: neither holds
  a purchase or lowers a `--max` plan. A stock addition is also held while
  the rulebook policy file is unreviewed or not in force
  ([Opening or adding stock](risk-policy.md#opening-or-adding-stock)).

## One measure each

Rule 1 is the only definition of concentration, rule 15 of net exposure, and
rule 19 of margin headroom. The stress result and the risk-reduction trim
read these rules and keep no levels of their own. The trim starts at rule 1's
act level and goes back to its watch level.

For rule 1, an issuer is an underlying joined with the share classes and ADR
lines you list under `issuer_groups`. Canary has no issuer data, so an
unlisted symbol is its own issuer. The worst case values every leg at zero,
at every strike, at today's price and at a 100% rise (`takeover_gap_pct`).
Index options and options on other underlyings give an issuer no credit.

## Expected earnings dates

Companies usually report on much the same weekday each year. While neither
Wall Street Horizon nor Nasdaq gives a current date for a US name, Canary
estimates one from the company's own past reports, as filed with the SEC:

- The estimate is last year's report for the same fiscal quarter plus 52
  weeks. The window opens ten trading sessions before it. It ends ten sessions
  after it, or at the legal deadline for the quarterly or annual report when
  that is later, and stays open until that report is filed.
- It is not an announcement. Rules 6, 7, 8 and 20 can read `watch` on it and
  say so. They never pass or act on it, and it credits no hedge. Outside the
  window they stay `unknown` and name the expected date.
- `canary rules` lists the names with an expected date. A row says "dates
  vary" when the company's past reports do not keep to a pattern.
- A name has no expected date when it is not listed on NYSE or Nasdaq, files
  with the SEC as a foreign company, or has no report from a year ago. The
  row says which.

A published date always replaces the estimate. `canary data health` shows
which source is in use and how recent the filings are.

## A rule that cannot see does not pass

Row outcomes are `pass`, `info`, `watch`, `act`, `unknown` and
`not_evaluated`.

- `unknown`: the rule applies but an input cannot be trusted, such as an
  unresolved earnings date or a missing delta. The row names the input.
- `not_evaluated`: the rule does not apply now, such as the tape rules
  outside the US session or the earnings rules for an index or fund.
- Partial data can show a breach and never clear one. Where a provable
  minimum already breaches a cap, the breach is reported as a lower bound.

Neither outcome is a pass, and the summary counts them apart. Read
`input_health` first: one row each for account, positions, earnings, regime
stage and tape.

Each row carries `observed`, `threshold` and an evidence string, so the
arithmetic can be checked. A reading exactly at a level is in that level,
except rule 19 (strictly below) and rule 12 (the band's edges are inside it).
An offender carries its own `status` against its own limits, so a second
issuer can read `watch` while the row reads `act`.

Rows in `alert` mode come first, then `track`, then `off`; within a mode
`act`, `watch`, `unknown`, `info`, `not_evaluated`, `pass`. Plain
`canary rules` hides passes, `--all` shows every row, `--symbol` narrows the
offenders to one underlying.

## Set your own limits

The limits live in `~/.config/ibkr/policies/rulebook-policy.toml` (or
`[rulebook].policy_file`). The installer and each daemon start write the file
from Canary's defaults when it is missing. It reads `default, unreviewed`
until you delete its `# Canary defaults, not yet reviewed.` line.

```sh
canary rules policy
canary rules policy set regime_confirmed.premium_budget_watch_pct=12
canary rules policy set modes.net_exposure=alert
canary rules policy set issuer_groups.NAME=AAA,AAB
canary rules policy reset regime_confirmed.premium_budget_watch_pct
canary rules policy reset --all
```

- `set` changes only the named keys, raises `policy_version`, and refuses an
  unknown key or invalid value before writing. `reset --all` rewrites the
  file from the template after a backup.
- `set` and `reset` run only from an interactive terminal. Run by an AI
  assistant, or without a terminal on standard input (a pipe, a scheduled
  job), they refuse and write nothing; `canary rules policy` reads the limits
  from anywhere.
- The daemon applies the file within 30 seconds. A hand edit applies only
  with a higher `policy_version`.
- A key missing from the file follows the default and is listed under
  `not in file`. A file that cannot be read never replaces the limits in
  force, and `canary rules` names the problem.
- Agent sessions can read the limits. Only you can change them.

## What history is kept

A row is recorded when its status changes, not at every evaluation.

```sh
canary rules history
canary rules history --rule single_name_exposure --since 2026-01-01 --json
```

The default is the last 7 days, 50 rows, newest first; `--limit` allows up to
500 and `--until` closes the window. Each row carries the policy identity
behind it, so a verdict from an older policy is not read as current.
