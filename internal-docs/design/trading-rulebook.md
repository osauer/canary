# Trading Rulebook

The Rulebook is a checklist of 20 rules. Every minute the daemon checks them
against the live book, to name operating mistakes that tend to repeat:
concentration, oversized option premium, earnings mismatch, hedge sizing and
margin headroom. Its verdicts are advisory. The public description is
[docs/understand/rulebook.md](../../docs/understand/rulebook.md).

Canary compiles in a default set of thresholds, the baseline `rulebook-v5`
(Version 5), in `internal/risk/rulebook_policy.go`. The owner's
`rulebook-policy.toml` overrides any subset of it. Every result carries a
fingerprint, a hash of the full policy in force, so a reader can tell which
thresholds produced it. The fingerprint's projection version is
`rulebook-fp-v8` (`RulebookPolicyFingerprintVersion`, in
`internal/rpc/brief.go`).

## Contract

- **Verdicts are advisory.** No Rulebook verdict changes `submit_eligible`,
  blockers, the freeze, pins, tokens or any gated broker write. A verdict
  reaches an order only as a `rule_<id>` warning on the preview, with scope
  `rulebook` and the rule's own severity (watch or act).
- **Two order paths read the numbers as limits.** The verdicts stay
  advisory, but two order paths outside the Rulebook read its policy numbers
  as limits. Both gates belong to the risk constitution (`risk-policy.toml`,
  see [risk-policy.md](risk-policy.md)), not to the Rulebook.
  - Option buys: while the constitution carries `[mandate]`,
    `mandate_premium` (`internal/rpc/mandate.go`) refuses an option buy past
    `option_name_act_pct` per name (15% of NLV, the account's net
    liquidation value), or past rule 3's act level for the book.
  - Stock additions: a stock addition reads rules 1, 12, 15, 16, 17, 18 and
    19 on the book after the purchase (`internal/risk/stock_add.go`). A row
    that cannot be measured holds the addition. A watch or act row stops a
    `--max` plan below the quantity that triggers it. On an exact quantity,
    the row is a warning the owner confirms
    ([position-add.md](position-add.md)). Rules 8 (earnings size)
    and 14 (FX) are evaluated too, and only warn; they never hold.
- **A rule that cannot see never passes.** Row status is one of
  `pass | info | watch | act | unknown | not_evaluated`. No missing input may
  produce `pass`. Partial data can show a breach but never clear one; a
  proven lower bound is rendered "≥ X%".
- **Missing positions or account make rows unknown.** When positions or
  account are pending, stale, absent or bound to another account, every
  portfolio-dependent row is `unknown`, with the source's reason.
  `RulesResult.InputHealth` carries one entry each for account, positions,
  regime_stage, earnings and tape.
- **Every result shows its evidence.** Each result carries `as_of`, input
  health, the policy fingerprint, `policy_status` and the effective `policy`.
  Every breach shows the observed value beside the threshold.
- **The daemon owns evaluation.** The pure evaluator lives in
  `internal/risk`. The daemon owns evaluation, the 75-second scope-bound
  cache that readers share, the alert lifecycle and the state in `daemon.db`.
  CLI, MCP, the app and Desk render the result and hold no policy. When a
  preview finds no fresh cached result and cannot complete a new evaluation,
  it carries a `rulebook_unavailable` warning instead of dropping the
  Rulebook warnings.
- **No standing market-data subscription.** Earnings dates are fetched in the
  background, never on the snapshot path that computes a result. No rule
  holds a standing market-data subscription.
- **One switch turns it off.** `features.rulebook.enabled` (default true)
  turns evaluation, alerts, the app card and preview warnings off together.
  It is a feature switch, not a policy exception.

## Policy and modes

- Thresholds live in the baseline (`DefaultRulebookPolicy`) or in the owner's
  file named by `[rulebook].policy_file`. A value is owner-approved by being
  written in that file. The compiled defaults are starting limits the owner
  adopted, not individually approved thresholds.
- `canary rules policy set|reset` writes only the keys that differ from the
  baseline. It is human-only: the CLI writes the file itself, so it refuses
  every origin but an interactive terminal, and the agent hooks refuse it
  earlier. Edits are version-gated. An
  unreadable or invalid file leaves the policy in force unchanged.
- `set` refuses retired keys: `cash_sell_only_pct`, `cash_reserve_min_pct`
  and top-level `net_exposure_*_pct`. A file that still carries one loads
  with the key ignored, and `policy_status` names it.
- Each rule has a mode: `off` (not evaluated), `track` (visible, no alert) or
  `alert`.
- The risk constitution records the id and version of the Rulebook policy it
  was approved against (its sibling pin), not the fingerprint. A mismatch
  shows version drift. A match is not approval of individual thresholds.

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
| 8 | `earnings_size_freeze` | name within 3 US sessions of earnings while its issuer is at rule 1's watch | ≤ 3 sessions; watch near an expected window | track |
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
| 20 | `earnings_premium_freeze` | any long option premium on a name within `earnings_freeze_sessions` of earnings | ≤ 3 sessions; acts; watch near an expected window | alert |

- **Reported limit (amendment 13).** `threshold` is the act band on an act
  row and the watch band otherwise. It is chosen in one place, after
  evaluation. Two-band rows also carry `watch_threshold` and
  `act_threshold`. Rising rules trigger at or above a band. Rule 5 triggers
  at or within its band, and rule 19 strictly below.
- **Ranking.** Rows rank hardest first: by impact in base currency where a
  rule has one, otherwise by severity and then rule number.
- **Regime set.** The daemon latches the regime stage in `daemon.db`: it
  keeps the last stage it read, so a restart does not reset thresholds to
  calm. It reads a set from that stage:

  | Regime stage | Set read |
  |---|---|
  | quiet, opportunity | calm |
  | early_warning, stabilization | early warning |
  | confirmed_stress, panic | confirmed |
  | data_quality | holds the latch |
  | an unrecognised stage | early warning |

  A stage older than `regime_stage_max_age_minutes` (240) is carried: the
  rule evaluates under the carried set and the calm set, and reports the
  worse. A stage never seen reads calm, and this is disclosed. Each row names
  its set in `regime_set`.
- **Index-put roles.** A long put on a `hedge_symbols` underlying (default
  SPY, SPX, SPXW, QQQ, IWM) is protection only while the book has gross-long
  exposure for it to protect. With no long book, or above
  `overhedge_multiple` times the widest band top, it is directional and gets
  no exemption. A leg without delta or price is unclassified and takes the
  stricter path. The comparison is in base currency.
- **Rules 2 and 12 are a pair.** Rule 2's protection tier and rule 12's act
  tier belong together. Removing one leaves an oversized hedge with no act
  anywhere.
- **Rule 13.** The 40 / 60 bands are owner-approved. The protection engine
  uses the 60% act line as a full-close candidate. Averaging down resets the
  basis and clears the flag. The guard against that is the preview warning on
  adding to a flagged line.
- **Rule 1's trim.** A person confirms it: Canary's scheduler never takes it,
  and Desk's standing mandate is refused it
  ([desk-execution.md](desk-execution.md), "What submit refuses").
- **Rule 12's trim.** Past the over-hedge line, the risk-reduction bucket
  offers a sale of index puts back to the band top: nearest expiry first, in
  whole contracts, for the owner to confirm on the device
  (`risk.AssessHedgeTrim`). Every unattended sale of a hedge-listed put stays
  refused, by the pre-authorised scheduler in every bucket and by Desk's
  standing mandate. A sale of the same put asking the same or less folds into
  the trim card at the larger size, never the sum.
- **Sell-only.** Sell-only is active while rule 3 or rule 15 is at watch or
  act, in any mode but off. It appears as `RulesResult.sell_only` and prints
  as a `holds` line. The code calls it a hold, but it is a preview warning
  and changes no submit eligibility (`RuleSellOnly`,
  `internal/risk/rulebook.go`). Amendment 20 sets which orders it applies to.

## Earnings rules (6, 7, 8, 20)

These four rules need each issuer's next earnings date.

- **No usable date.** An ordinary issuer without a usable next date is
  `unknown`. That is decided before any option-side or size test. Unknown,
  stale, conflicting or withdrawn dates never pass.
- **Sources.** Nasdaq is the primary source. The IBKR Wall Street Horizon
  (WSH) feed is consulted only when the account holds the subscription,
  which is checked once for the account at startup, daily while it is held
  and hourly while it is not. It is asked for each name twice a day, Nasdaq
  once. A date from either is current for a day after it was read, also when
  a later request got no answer, and stale after that. When published dates
  differ, the result is `conflicting_sources`; a retained prior date from a
  source that has stopped answering past the daily refresh window neither
  marks a live answer from the other source stale nor conflicts with an
  updated live date. Parsers are strict: an ambiguity is a typed unknown,
  never a guessed date.
- **Expected window.** A US-listed name with no current date from either
  source carries a window estimated from its past releases
  (`internal/earningsdates`), read from the published list
  (`internal/daemon/earnings/releases.go`). It is a layer over the resolution,
  not a provider: nothing about it is stored in `daemon.db`, and a published
  date always replaces it.
  - It may turn an earnings rule from `unknown` to `watch`. It never yields
    `pass` or `act`, and `EarningsInput.Known` stays false beside it, so rule 1
    credits no hedge on it. Letting a window clear a rule is a policy change.
  - Rules 8 and 20 watch from `earnings_freeze_sessions` before the window
    opens; rule 7 on a short option that outlives the opening; rule 6 on an
    out-of-the-money long option that expires before the window ends.
  - Sources that disagree, a withdrawn date and every exemption stand
    unchanged. A name whose published date passed inside the window has
    reported, so the window is dropped.
  - The list is fetched once a day, only while a name needs it. A file that
    fails its checks never replaces the one held; past 45 days a list is not
    used.
- **Date history.** Every published date is kept as an `earnings_events` row
  and never deleted. A provider that still shows a passed date answers
  `no_date_published` for that fetch (amendment 8). The name then reads
  `reported`, from the kept date, and the rules stay `unknown` until a next
  date is published (`applyEarningsEvents`).
- **Exemptions.** An exempt holding is `not_evaluated` or listed in `Exempt`,
  never `pass`. Three things exempt a holding:
  - a security type with no issuer earnings by nature (index, future, fund,
    bond, bill, cash, commodity);
  - a stock-only holding that the broker identifies as an ETF by exact
    contract id;
  - a reviewed `terminal_non_reporting` record bound to the exact contract id,
    symbol and `STK`.

  The ETF identity and the terminal record do not exempt option legs on the
  same symbol from these rules. Rule 1's hedge credit reads the ETF identity
  separately (amendment 15). An expired or conflicting record fails closed
  as `unknown`.
- **Time of day.** Comparisons run in US Eastern time, with the
  announcement's time of day. An after-close print on an option's expiry day
  does not breach rule 7. An unknown time of day is treated conservatively
  and disclosed. Rule 8 counts US sessions.
- **Manual override.** The owner can still pin a date with
  `features.rulebook.earnings_overrides`. A pinned date before today reads as
  absent. No product surface asks for a hand-typed date.
- **Terminal evidence.** `[rulebook].terminal_evidence_file` names a private
  `0600` JSON file, imported at startup only. SQLite is the served authority.
  - A record needs the exact contract id, symbol and `STK`, two independent
    allowlisted primary sources, and a `revalidate_after` at most 366 days
    after `verified_at`.
  - A removed contract leaves a tombstone that only newer evidence can lift.
  - To revoke everything, import an empty `contracts` array with a newer
    `reviewed_at`. Removing the config path keeps the committed records.
  - A rejected or missing import does not fail startup. The committed
    revision stays, and the error shows on `canary status`.
  - A current record also stops quote probing of that stock.

  Schema and validation: `internal/daemon/earnings/terminal.go`.

## One definition per measure

Each measure below has one definition, a Rulebook rule. The stress read and
the protection engine keep no threshold of their own for these measures.
Without the Rulebook reading, the stress row is a data-quality watch, never a
pass.

| Measure | Only definition | Readers |
|---|---|---|
| Concentration | rule 1 (and rule 16's watch) | stress concentration row; protection risk-reduction trims at rule 1's act back to its watch (`risk.PlanIssuerTrim`) |
| Net exposure | rule 15, regime-banded | stress exposure row and `net_delta_high`: watch is a watch, act an act, act under the confirmed set is urgent |
| Margin headroom | rule 19 | stress margin row and `margin_cushion_low`; an act cuts back to rule 19's watch |
| Premium budget | rule 3 | budget governor's `basis = "rulebook"`: triggers at act, cuts to the watch level of the set in force ([budget-governor.md](budget-governor.md)) |

## Alerts and history

- The daemon feeds complete Rulebook results into its alert system (the
  alert authority). Watch and act rows in `alert` mode open or escalate an
  episode: one alert that stays open until a result clears it.
- Only a current, complete result bound to the account and positions can
  clear an episode. It must carry exactly the 20 rule ids and the five health
  sources.
- Between two evaluations the alerts keep the last result for at most 75
  seconds. A lost session, a changed or withdrawn book or a changed policy
  uncovers them at the next 30-second heartbeat. An order frame does not: no
  rule reads an order, and the daemon's own read of the open orders brings
  some every minute. An order preview is still judged anew after one.
- On rules 6-8, `not_evaluated` clears an episode only when every exempt
  symbol has matching current typed authority in the same result. The other
  accepted reasons are off-session tape (rules 9, 10), no long book (12) and
  no long option (3).
- Status transitions are appended to `daemon.db` best-effort. A failed append
  leaves a gap. The history proves neither adherence nor broker causality.

## Amendments

Go comments cite these numbers, so they never change. Each item states a
rule in force today.

1. Earnings dates come from Nasdaq plus a manual override. An unknown date
   renders as `unknown`. Amendment 5 adds the WSH feed, and amendment 23
   keeps the override off every product surface.
2. Enforcement is advisory, plus preview warnings. There is no hard block.
3. The app shows a card with a drill-in, not a tab.
4. The agent hook allowlists read-only `canary rules` and `canary orders`.
5. The WSH feed joins Nasdaq. Each provider's outcome stays independent.
   `not_entitled` is an account notice, not a source failure.
6. Reviewed `terminal_non_reporting` evidence for an exact contract exempts
   it from rules 6-8. It is never a pass and never applies ticker-wide.
7. An exact broker identity observation exempts a stock-only nonissuer
   holding.
8. Nonissuer security types are classified before any provider poll. An
   unentitled WSH subscription does not exist for any decision. A fetched
   date that has already passed is `no_date_published` for that provider's
   answer. The name's own status reads `reported` from the kept date (see
   Earnings rules).
9. Rule modes are `off | track | alert`. Rules 9-11 default to off, rule 14
   to track, and rules 6 and 8 to track.
10. An index put is protection only against a gross-long book and below the
    over-hedge line. Otherwise it is directional.
11. The owner policy file and `canary rules policy set|reset` ship. Rule 15
    exists and defaults to track. Rule 2 counts a losing line at the price
    paid. The governor has `basis = "rulebook"`.
12. `overhedge_multiple` (default 2, range 1-10) is one key for both the rule
    12 act line and the protection classification line. `cash_sell_only_pct`
    is retired.
13. One reported limit per verdict (see The 20 rules). Rule 12's range edges
    belong to the range.
14. Rule 5 triggers at or within its limits (14 and 7 days, inclusive).
15. Rule 1 is the only definition of concentration: the worst-case loss per
    issuer.
    - `issuer_groups` joins share classes.
    - A long option earns hedge credit only when it expires after the next
      earnings and at least `hedge_min_days` out.
    - The credit fails closed. While an issuer's next earnings date is
      unknown (none published, reported with no next date, stale, conflicting,
      withdrawn or not checked yet), none of its long options earns credit,
      however far out they expire. The leg says "earnings date unknown".
    - An issuer that reports no earnings has no date to wait for and needs
      `hedge_min_days` only. That covers an exempt holding (see Earnings
      rules) and an ETF held as stock beside options on it, proven by the
      stock's exact contract id. Options on an ETF that is not itself held
      carry no such proof, so outside the built-in index list (SPX, SPXW, SPY,
      QQQ, IWM) they earn no credit.
    - One known date is enough for a grouped issuer.
    - Unbounded upside loss is sized at `takeover_gap_pct`.
    - Rules 16, 17 and 18 exist as watch-only rows.
    - Rule 8's size test is rule 1's verdict.
    - Protection's `single_name_target_pct_nlv` is retired.
16. Rule 15 is the only definition of net exposure. A separate, lower stress
    act level would be a new regime band in the owner's file, which is an
    owner decision.
17. This amendment has five parts.
    - R1: rule 3 becomes the premium budget, and keeps its stable id
      `cash_sell_only`. Its watch tightens by regime. Its act is 35 in every
      set by default, so a rise in volatility alone forces no sale.
      Protection premium is shown beside the budget, not counted in it.
    - R2: `cash_reserve_min_pct` is retired.
    - R3: sell-only is a result-level fact.
    - R4: rule 15's bands become regime-conditional; its mode stays track.
    - R5: a long book with no protection reads rule 12 at 0% coverage,
      `watch`, reason `unhedged`.
18. Rule 19, margin headroom, exists with mode alert. Missing excess
    liquidity is `unknown`. Rule 19 never trims and drives no proposal
    bucket.
19. This amendment has four parts.
    - R1: the stress margin row reads rule 19. The urgent tier is dropped,
      and restoring one is an owner decision.
    - R2: rule 19 warns every buy at watch or act.
    - R3: rule 19 judges the worse of current and look-ahead excess
      liquidity. A look-ahead figure alone never stands in for a missing
      current one.
    - R4: rule 19 also warns a sale that opens or adds to a short.
20. Two decisions carry this number. Code citing "amendment 20" means the
    first.
    - Rule 15 holds only an opening or adding order that pushes the side it
      flags. Rule 3 holds only a buy that adds option premium, never a
      stock, bill or bond buy. Close and reduce are never held. On order
      previews the hold is a warning. The stock addition planner holds an add
      on rule 15 only when it leaves the book further from zero.
    - A learned earnings date is kept as an event (see Earnings rules).
21. Rule 20 exists. Its default mode, `alert`, is a proposed default, not an
    owner decision; the owner's file decides the mode. An option buy on an
    offending name carries `rule_earnings_premium_freeze`.
22. An earnings override before the current US Eastern day is treated as
    absent.
23. No surface asks for a hand-typed earnings date. WSH is consulted only
    with the subscription. Without a current date from it or from Nasdaq, an
    expected window may raise a watch (see Earnings rules).
24. Hedge credit follows expiry. A long option that earns hedge credit
    offsets stock and the short options that expire no later than it. It
    never offsets a short option that expires later. An unknown expiry on
    either side offsets nothing. The credit on stock is unchanged. This is
    the rule the order cap already applies to short legs. Rules 1, 8, 17 and
    18, the issuer trim and the stock-add sizing read this one netting
    (`internal/risk/concentration.go`, `netByExpiry`). An issuer with no
    short option outliving a long nets exactly as before.

    Rule 16 sums each line's present dollar delta without netting by
    expiry. This is not an owner decision. Whether the delta swing should
    also net by expiry is open.

## Not built

- A regime-aware preview warning on selling a hedge wing (rule 12).
- Carried-forward greeks off-session. Before the open, legs without a live
  delta take the stricter non-protection path.
- An act tier or preview warning for rule 14. On a book that is structurally
  in foreign currency, it would fire on every order.
- Rule 8 as a quantified earnings-event loss. It is a size proxy.
