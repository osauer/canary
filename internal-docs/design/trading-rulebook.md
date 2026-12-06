# Trading Rulebook

The Rulebook is a 20-rule checklist the daemon evaluates every minute against
the live book, to name repeatable operating mistakes: concentration, oversized
option premium, earnings mismatch, hedge sizing, margin headroom. This page is
for anyone changing a rule, a threshold or a reader of the result. The public
description is [docs/docs/understand/rulebook.md](../../docs/docs/understand/rulebook.md).

State, checked against the code 2026-12-06 10:13 CET: built and running. The compiled
baseline is `rulebook-v5` (Version 5, fingerprint projection `rulebook-fp-v8`,
`internal/risk/rulebook_policy.go`); the owner's `rulebook-policy.toml`
overrides any subset of it.

## Contract

- A verdict is advisory. No Rulebook verdict changes `submit_eligible`,
  blockers, the freeze, pins, tokens or any gated broker write. It reaches an
  order only as a `rule_<id>` warning on the preview (scope `rulebook`,
  severity the rule's own watch or act).
- Two order paths read the Rulebook policy's numbers as limits, apart from its
  verdicts. Both gates belong to the risk constitution, not to the Rulebook.
  While the constitution carries `[mandate]`, `mandate_premium`
  (`internal/rpc/mandate.go`) refuses an option buy past
  `option_name_act_pct` per name (15% of NLV, owner decision 2026-10-23 18:22
  CEST) or past rule 3's act level for the book. A stock addition reads rules
  1, 12, 15, 16, 17, 18 and 19 on the book after the purchase
  (`internal/risk/stock_add.go`): a row that cannot be measured holds it;
  a watch or act row stops a `--max` plan below that quantity and is a
  warning the owner confirms on an exact quantity
  ([position-add.md](position-add.md)). Rules 8 (earnings size) and 14 (FX)
  are evaluated too and only warn; they never hold.
- A rule that cannot see never passes. Row status is `pass | info | watch |
  act | unknown | not_evaluated`; no missing input may produce `pass`. Partial
  data may indict (a proven lower bound, rendered "≥ X%"), never acquit.
- When positions or account are pending, stale, absent or bound to another
  account, every portfolio-dependent row is `unknown` with the source's
  reason. `RulesResult.InputHealth` carries one entry each for account,
  positions, regime_stage, earnings and tape.
- Every result carries `as_of`, input health, the policy fingerprint,
  `policy_status` and the effective `policy`. Every breach shows the observed
  value beside the threshold.
- The pure evaluator lives in `internal/risk`; the daemon owns evaluation, the
  75-second scope-bound cache readers share, the alert lifecycle and the
  state in `daemon.db`. CLI, MCP, the app and Desk render and hold no policy.
  An expired preview read that cannot complete returns `rulebook_unavailable`
  instead of dropping warnings.
- Earnings fetches never run on the snapshot path, and no rule holds a
  standing market-data subscription.
- `features.rulebook.enabled` (default true) turns evaluation, alerts, the app
  card and preview warnings off together. It is a feature switch, not a policy
  exception.

## Policy and modes

- Thresholds live in the baseline (`DefaultRulebookPolicy`) or in the owner's
  file named by `[rulebook].policy_file`. A value is owner-approved by being
  written in that file; the compiled defaults are starting limits the owner
  adopted on 2026-09-23 08:37 CEST, not individually approved thresholds.
- `canary rules policy set|reset` writes only keys that differ from the
  baseline and is human-only in agent sessions. Edits are version-gated. An
  unreadable or invalid file keeps the policy in force.
- Retired keys (`cash_sell_only_pct`, `cash_reserve_min_pct`, top-level
  `net_exposure_*_pct`) are refused by `set`; a file that still carries one
  loads with the key ignored and named in `policy_status`.
- Each rule has a mode: `off` (not evaluated), `track` (visible, no alert) or
  `alert`.
- The risk constitution's sibling pin compares the Rulebook policy's id and
  version, not its fingerprint. It detects version drift; it is not
  threshold-level approval.

## The 20 rules

Defaults below are the compiled baseline. Rules 3, 4, 12 and 15 take their
thresholds from one of three regime sets (`[regime_calm]`,
`[regime_early_warning]`, `[regime_confirmed]`), shown calm / early warning /
confirmed.

| # | Rule id | Measure | Default threshold | Mode |
|---|---|---|---|---|
| 1 | `single_name_exposure` | worst-case loss per issuer / NLV, every leg netted | watch ≥ 30, act ≥ 40; illiquid 20 / 30 | alert |
| 2 | `option_line_premium` | one long option line / NLV, a losing line at the price paid | watch ≥ 5, act ≥ 10; protection 15 / 25 | track |
| 3 | `cash_sell_only` | premium budget: premium at risk of every long option / NLV, protection included | watch ≥ 25 / 20 / 15; act ≥ 35 in every set | alert |
| 4 | `extrinsic_budget` | long-option time value / NLV, protection excluded | watch ≥ 10 / 7.5 / 5; act ≥ 15 / 12 / 10 | alert |
| 5 | `expiry_runway` | long option days to expiry, unless ≥ 0.70 delta in the money or protection | watch ≤ 14; act ≤ 7 | alert |
| 6 | `catalyst_coverage` | out-of-the-money long option expiring before the next earnings | expiry before earnings | track |
| 7 | `overwrite_earnings` | short option spanning earnings; short-put assignment ≥ 10% NLV a line or ≥ 20% a name escalates | see earnings rules | alert |
| 8 | `earnings_size_freeze` | name within 3 US sessions of earnings while its issuer is at rule 1's watch | ≤ 3 sessions | track |
| 9 | `red_on_green` | stock down ≥ 1.5% on the day while SPY is up ≥ 0.5% | US session only | off |
| 10 | `winner_trim` | stock up ≥ 4% on the day with exposure ≥ 15% NLV | US session only | off |
| 11 | `green_day_action` | positive daily P&L while an act-level rule is open | `info` only | off |
| 12 | `hedge_integrity` | protection short delta / gross long delta | band 25–35 / 30–50 / 40–70, watch outside; act above `overhedge_multiple` (2) × the top | alert |
| 13 | `exit_discipline` | long option loss / premium paid, protection exempt | watch ≥ 40; act ≥ 60 | alert |
| 14 | `fx_exposure` | non-base-currency NLV / NLV | watch ≥ 60, never acts | track |
| 15 | `net_exposure` | signed exposure of every name, hedges included / NLV | watch ≥ 100 / 100 / 75; act ≥ 150 / 130 / 100 | track |
| 16 | `delta_swing` | one issuer's dollar delta / NLV; never acts | watch ≥ 30 | track |
| 17 | `cluster_stress` | loss when an owner-declared cluster falls 30% together / NLV; never acts | watch ≥ 15 | track |
| 18 | `loss_budget` | one issuer's worst-case loss / effective risk capital; never acts | watch ≥ 100 | alert |
| 19 | `margin_headroom` | broker excess liquidity / NLV, the worse of current and look-ahead | watch < 30; act < 15; equality passes | alert |
| 20 | `earnings_premium_freeze` | any long option premium on a name within `earnings_freeze_sessions` of earnings | ≤ 3 sessions; acts | alert |

- Reported limit (amendment 13): `threshold` is the act band on an act row and
  the watch band otherwise, chosen in one place after evaluation; two-band
  rows also carry `watch_threshold` and `act_threshold`. Rising rules trigger
  at or above a band; rule 5 at or within; rule 19 strictly below.
- Ranking is hardest first: impact in base currency where a rule has one,
  otherwise severity and then rule number.
- Regime set. The daemon latches the regime stage in `daemon.db` (quiet and
  opportunity read calm; early_warning and stabilization read early warning;
  confirmed_stress and panic read confirmed; data_quality holds the latch; an
  unrecognised stage reads early warning). A stage older than
  `regime_stage_max_age_minutes` (240) is carried: the rule evaluates under the
  carried set and the calm set and reports the worse. A stage never seen reads
  calm, disclosed. Each row names its set in `regime_set`.
- Index-put roles. A long put on a `hedge_symbols` underlying (default SPY,
  SPX, SPXW, QQQ, IWM) is protection only while the book has gross-long
  exposure for it to protect. With no long book, or above `overhedge_multiple`
  times the widest band top, it is directional and gets no exemption. A leg
  without delta or price is unclassified and takes the stricter path. The
  comparison is in base currency (fixed 2026-11-14).
- Rule 2's protection tier and rule 12's act tier are a pair. Removing one
  leaves an oversized hedge with no act anywhere.
- Rule 13: the owner approved the 40 / 60 bands on 2026-08-12. The protection
  engine uses the 60% act line as a full-close candidate. Averaging down
  resets the basis and clears the flag; the preview warning on adding to a
  flagged line is the guard.
- Rule 12's trim (owner decision 2026-11-14 05:45 CET, "Trim card for my
  tap"): past the over-hedge line the risk-reduction bucket offers a sale of
  index puts back to the band top, nearest expiry first, whole contracts, for
  the owner to confirm on the device (`risk.PlanHedgeTrim`). Every unattended
  sale of a hedge-listed put stays refused, by the pre-authorised scheduler in
  every bucket and by Desk's standing mandate (rule of 2026-11-04 21:04 CET).
  A sale of the same put asking the same or less folds into the trim card at
  the larger size, never the sum (owner instruction 2026-11-17 21:22 CET).
- Sell-only (`RulesResult.sell_only`, printed as a `holds` line): active while
  rule 3 or rule 15 is at watch or act in any mode but off. The code calls
  this a hold; it is a preview warning and changes no submit eligibility
  (`RuleSellOnly`, `internal/risk/rulebook.go`). Amendment 20 sets which
  orders it applies to.

## Earnings rules (6, 7, 8, 20)

- An ordinary issuer without a usable next date is `unknown`, decided before
  any option-side or size test. Unknown, stale, conflicting or withdrawn dates
  never pass.
- Nasdaq is the primary source. The IBKR Wall Street Horizon feed is consulted
  only when the account holds the subscription, probed once at startup and
  then daily. Differing published dates are `conflicting_sources`. Parsers are
  strict: ambiguity is a typed unknown, never a guessed date.
- Every published date is kept as an `earnings_events` row and never deleted.
  A date that has passed reads `reported`; the rules stay `unknown` until a
  next date is published.
- Exemptions, each `not_evaluated` or listed in `Exempt`, never `pass`:
  a security type with no issuer earnings by nature (index, future, fund,
  bond, bill, cash, commodity); a stock-only holding the broker identifies as
  an ETF by exact contract id; a reviewed `terminal_non_reporting` record
  bound to exact contract id, symbol and `STK`. None of them exempts option
  legs on the same symbol. An expired or conflicting record fails closed as
  `unknown`.
- Comparisons run in US Eastern time with the announcement's time of day. An
  after-close print on an option's expiry day does not breach rule 7; an
  unknown time of day is treated conservatively and disclosed. Rule 8 counts
  US sessions.
- The override `features.rulebook.earnings_overrides` remains for the owner. A
  pin before today reads as absent. No product surface asks for a hand-typed
  date (owner, 2026-10-31 11:39 CET).
- Terminal evidence: `[rulebook].terminal_evidence_file` names a private
  `0600` JSON file imported at startup only; SQLite is the served authority.
  A record needs exact contract id, symbol and `STK`, two independent
  allowlisted primary sources, and a `revalidate_after` at most 366 days after
  `verified_at`. A removed contract leaves a tombstone that only newer
  evidence can lift. To revoke everything, import an empty `contracts` array
  with a newer `reviewed_at`; removing the config path keeps the committed
  records. A rejected or missing import no longer fails startup (owner
  decision 2026-09-26): the committed revision stays and the error shows on
  `canary status`. A current record also stops quote probing of that stock
  (owner decision 2026-09-30). Schema and validation:
  `internal/daemon/earnings_terminal.go`.

## One definition per measure

The stress read and the protection engine keep no threshold of their own for
these measures. Without the Rulebook reading, the stress row is a data-quality
watch, never a pass.

| Measure | Only definition | Readers |
|---|---|---|
| Concentration | rule 1 (and rule 16's watch) | stress concentration row; protection risk-reduction trims at rule 1's act back to its watch (`risk.PlanIssuerTrim`) |
| Net exposure | rule 15, regime-banded | stress exposure row and `net_delta_high`: watch is a watch, act an act, act under the confirmed set is urgent |
| Margin headroom | rule 19 | stress margin row and `margin_cushion_low`; an act cuts back to rule 19's watch |
| Premium budget | rule 3 | budget governor's `basis = "rulebook"`: triggers at act, cuts to the watch level of the set in force ([budget-governor.md](budget-governor.md)) |

## Alerts and history

- The daemon maps complete Rulebook results into the alert authority. Watch
  and act rows in `alert` mode open or escalate an episode. Only a current,
  complete result bound to the account and positions can clear one, and it
  must carry exactly the 20 rule ids and the five health sources.
- On rules 6-8 `not_evaluated` clears an episode only when every exempt symbol
  has matching current typed authority in the same result. Other accepted
  reasons: off-session tape (9, 10), no long book (12), no long option (3).
- Status transitions are appended to `daemon.db` best-effort. A failed append
  leaves a gap; the history proves neither adherence nor broker causality.

## Amendments

Go comments cite these numbers. Each line is the decision in force.

1. Earnings dates come from Nasdaq plus a manual override; unknown renders
   `unknown`.
2. Enforcement is advisory plus preview warnings; no hard block.
3. The app shows a card with a drill-in, no tab.
4. The agent hook allowlists read-only `canary rules` and `canary orders`.
5. 2026-07-21: the WSH feed joins Nasdaq; provider outcomes stay independent;
   `not_entitled` is an account notice, not a source failure.
6. 2026-07-21: reviewed exact-contract `terminal_non_reporting` evidence
   exempts rules 6-8; never a pass, never ticker-wide.
7. 2026-07-23: an exact broker identity observation exempts a stock-only
   nonissuer holding.
8. 2026-08-03 11:24 CEST, operator: nonissuer security types are classified
   before any provider poll; an unentitled WSH subscription does not exist for
   any decision; a fetched elapsed date is `no_date_published`.
9. 2026-08-10, operator: rule modes `off | track | alert`; rules 9-11 default
   off, rule 14 track, rules 6 and 8 track.
10. 2026-08-10: an index put is protection only against a gross-long book and
    below the over-hedge line; otherwise directional.
11. 2026-09-23 08:37 CEST, operator: the owner policy file and `canary rules
    policy set|reset` ship; rule 15 added (track); rule 2 counts a losing line
    at the price paid; the governor gains `basis = "rulebook"`.
12. 2026-09-23 22:07 CEST, operator: `overhedge_multiple` (default 2, range
    1-10) is one key for both the rule 12 act line and the protection
    classification line; `cash_sell_only_pct` retired.
13. 2026-09-26, operator: one reported limit per verdict (see The 20 rules).
    Rule 12's range edges belong to the range.
14. 2026-09-26, operator: rule 5 triggers at or within its limits (14 and 7
    days inclusive).
15. 2026-09-26, operator: rule 1 is the only definition of concentration, the
    worst-case loss per issuer. `issuer_groups` joins share classes; a long
    option earns hedge credit only when it expires after the next earnings and
    at least `hedge_min_days` out; unbounded upside loss is sized at
    `takeover_gap_pct`. Rules 16, 17 and 18 added as watch-only rows. Rule 8's
    size test is rule 1's verdict. Protection's `single_name_target_pct_nlv`
    retired.
16. 2026-09-26, operator: rule 15 is the only definition of net exposure. A
    separate lower stress act level would be a new regime band in the owner's
    file, an owner decision.
17. 2026-09-30, operator: R1 rule 3 becomes the premium budget (stable id
    `cash_sell_only` kept); its watch tightens by regime and its act is 35 in
    every set by default (reviewer decision 10:12 CEST), so a rise in
    volatility alone forces no sale. Protection premium counted from
    2026-10-27 19:52 CET (owner: "Count it") until 2026-11-22 12:40 CET
    (commit `331bfba2`); since then it is shown beside the budget, not counted. R2 `cash_reserve_min_pct`
    retired. R3 sell-only is a result-level fact. R4 rule 15's bands become
    regime-conditional; mode stays track. R5 a long book with no protection
    reads rule 12 at 0% coverage, `watch`, reason `unhedged`.
18. 2026-09-30, owner 12:35 CEST: rule 19 margin headroom added, mode alert.
    Missing excess liquidity is `unknown`. It never trims and drives no
    proposal bucket.
19. 2026-09-30, reviewer decisions 13:18 and 13:40 CEST under the owner's
    standing instruction: R1 the stress margin row reads rule 19; the urgent
    tier is dropped, and restoring one is an owner decision. R2 rule 19 warns
    every buy at watch or act. R3 rule 19 judges the worse of current and
    look-ahead excess liquidity; a look-ahead figure alone never stands in for
    a missing current one. R4 it also warns a sale that opens or adds to a
    short.
20. Two decisions carry this number. Code citing "amendment 20" means the
    first.
    - 2026-10-27 17:24 CET, owner: "change rule 15 so an order that moves
      net exposure toward zero is allowed and one that moves it away is
      blocked". Rule 15 holds only an opening or adding order that pushes the
      side it flags. Rule 3 holds only a buy that adds option premium, never
      a stock, bill or bond buy. Close and reduce are never held. On order
      previews the hold is a warning; the stock addition planner holds an add
      on rule 15 only when it leaves the book further from zero.
    - 2026-10-31: a learned earnings date is kept as an event (see Earnings
      rules).
21. 2026-10-31: rule 20 added. Default mode `alert` was proposed by the build;
    the owner's file decides. An option buy on an offending name carries
    `rule_earnings_premium_freeze`.
22. 2026-10-31: an earnings override before the current US Eastern day is
    treated as absent.
23. 2026-10-31, owner 11:39 CET: no surface asks for a hand-typed earnings
    date; WSH is consulted only with the subscription.
24. 2026-12-06, owner 20:48 CET ("yes to both", on an outside review's
    finding): hedge credit follows expiry. A long option that earns hedge
    credit offsets stock and the short options that expire no later than it,
    never a short option that expires later; an unknown expiry on either
    side offsets nothing. Before, every leg of an issuer was netted in one
    sum, so a 30-day long put cancelled a 365-day short put that it leaves
    standing alone eleven months of the year. The credit on stock is
    unchanged. It is the rule the order cap already applies to short legs
    ("Expires no earlier", 2026-10-07 12:28 CEST). Rules 1, 8, 17 and 18,
    the issuer trim and the stock-add sizing read the one netting
    (`internal/risk/concentration.go`, `netByExpiry`). An issuer with no
    short option outliving a long nets exactly as before.

    Build's reading, not the owner's decision: rule 16 is left as it was. It
    sums each line's present dollar delta, a figure for today in which no
    hedge credit is given or withheld, so a 30-day long put's delta still
    nets against a 365-day short put's there. The review that led to the
    decision listed rule 16 among the rules covered; whether the delta
    swing should also net by expiry is open.

## Not built

Carried from earlier revisions; the first two were not re-verified on
2026-12-06.

- A regime-aware preview warning on selling a hedge wing (rule 12).
- Carried-forward greeks off-session. Before the open, legs without a live
  delta take the stricter non-protection path.
- An act tier or preview warning for rule 14. On a structurally foreign-currency
  book it would fire on every order.
- Rule 8 as a quantified earnings-event loss; it is a size proxy.
