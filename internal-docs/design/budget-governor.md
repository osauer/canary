# Budget governor (options premium at risk, reduce by rule)

The governor turns long option premium above a budget into close-or-reduce
proposals, chosen by rule. For anyone changing
`internal/daemon/proposal_budget.go` or `[buckets.budget_reduction]`. State
2026-12-06 09:56 CET: built and merged to main (Canary 5ca14221). The bucket
is absent from the embedded default and off until the owner writes its table
into the protection policy file.

## Contract

- Every row is a SELL of a long option that reduces or closes.
- Protection legs are never selected: a leg the option-purpose derivation
  calls protection, or an option covering a stock position. A hedge-listed
  long put (Rulebook `hedge_symbols`) follows its measured whole-book role:
  protection is never selected, an unmeasured put is left out and counted,
  and one measured as directional is a line like any other (owner,
  2026-11-14 06:18 CET, "No, measured role";
  [option-exit-policy.md](option-exit-policy.md)). Its sale is never
  automatic and its preview measures the role again.
- A leg of a multi-leg unit is measured but never trimmed alone
  (`strategy_workflow_required`). A stale mark blocks its order
  (`fresh_option_quote_required`). Nil is unavailable, never zero.
- The governor places nothing. `mode = "shadow"` (the default) lists rows that
  preview and submit refuse (`shadow_mode`); `mode = "active"` makes them
  ordinary proposals under every gate. Canary sends a row itself on two
  paths only: the pre-authorisation scheduler, for a bucket listed under
  `[authority].pre_authorised` and with the device-confirmed standing
  authority in force, and an owner-signed queued authorisation for the open
  ([queued-authorisations.md](queued-authorisations.md)).
- Every row sets `never_skip_veto`: a reduction to budget sells premium the
  owner chose to hold, so it waits the full veto window even under the latch.
- The code carries no cap that acts. Until the owner writes the numbers the
  status is `needs_your_number`.

## Owner decisions

- 2026-09-21, D1: "the risk constitution's floor and declared risk capital
  stand as written". D3: "Reduce-only automation: Canary places the protective
  orders it already proposes: GTC trailing stops on uncovered stock and ETF
  lines, option loss exits, and, while the brake is latched, reductions back
  to budget. Phone notice first, thirty-minute veto, then it runs." (Built as
  the pre-authorised buckets.) D4: the owner asked for
  an options mandate "a bit more aggressive" than proposed, which the product
  manager set as "total premium at risk at most 40% of the declared risk
  capital, at most 15% per line. These caps are proposals the owner confirms
  by writing them into the policy file; the code carries no default that
  acts." Keys:
  `premium_at_risk_pct_of_risk_capital`, `per_line_pct_of_risk_capital`.
  The proposal's third number, 20% new premium per calendar month, is not
  built.
- Shipping a release that contains the governor is not approval to activate
  it: activation is the owner writing the table and the mode.
- 2026-09-23: exposure is limited relative to cash at all times, not only
  after a drawdown (`basis = "rulebook"`).
- 2026-09-30 09:10 CEST, "GO – I love it. Build 1-3": the ranking below.
  Largest loss first is exit discipline, not a way to choose what to sell.
- 2026-09-30, Rulebook amendment 17: the cash reserve is retired; the total
  pass reads the Rulebook's premium budget.
- 2026-09-30 12:35 CEST: "no shadow, armed. Human need to approve anyway. Do
  all follow-ups." It restates 2026-09-28 ("armed instead of shadow … human
  has to approve trades anyways") and removes the review gate of 09:10 and its
  fail-closed extension (reviewer, 10:52). The configured `mode` is the only
  switch.
- 2026-09-30 13:18 CEST (reviewer): the stress-open delay covers
  discretionary-scale rows only.
- 2026-11-14 06:36 CET: an order is also sized with the order gate's own test.

## Basis

- `declared_risk_capital` (default): the two percentage keys, against
  `capital.declared_risk_capital` in the risk constitution, not NLV or
  effective risk capital. It acts only while the drawdown block tier is
  latched or breached; otherwise the status says why
  (`constitution_unapproved`, `not_latched`, `currency_mismatch`,
  `unmeasurable`). `enforcement_shadow` is no longer set: the
  constitution's shadow enforcement class is retired.
- `rulebook`: the Rulebook's limits as shares of NLV. A line is cut to
  `option_line_act_pct`; when the book's premium at risk reaches
  `premium_budget_act_pct` of the regime set in force, lines are sold until it
  is back at that set's `premium_budget_watch_pct`. No brake is awaited and
  the two percentage keys must be absent. The act level is the same in every
  regime set by default, so a rise in volatility alone starts no sale; once
  it is reached under confirmed stress the cut goes to the stress watch
  level.
- Under `rulebook` an active governor can sell against Canary's default
  limits. The Rulebook file's review state is advisory: `rulebook_review` is
  on the status and every row names it when it is not a reviewed owner file.

## Ranking

The per-line pass runs first, in whole contracts. The total pass then sells
whole contracts in this order, on both bases:

1. Rulebook rules relieved, most first: the open watch or act rows (rules 1,
   2, 4, 5, 13, 16, 18) on which the line or its issuer is a measured
   offender, read from the Rulebook result the daemon holds. Without one the
   status says `ranking_without_rulebook`.
2. Time-value share, highest first; unknown last.
3. Unrealised loss, largest first; then line value; then contract id.

- `max_order_notional` caps one order; the rest waits for the next cycle. An
  order is also held to the `[order_limits]` cap and to `max_option_contracts`
  unless the gate passes it as a delta-reducing exit. No cap is lifted.
- Ignoring a row, or locking its holding, takes its line out of the ranking;
  it still counts in the total.
- Under confirmed stress the discretionary option rows are sent no earlier
  than 30 minutes after the open instead of 15; stops and loss exits keep 15.
  The offsets are compiled in `internal/daemon/proposal_readiness.go`.

## Change control and accepted risk

- The owner changes a cap, the mode or the bucket by editing the protection
  policy file and bumping `policy_version`. An exception can only make the
  governor propose less.
- Caps are measured on marks, so a wide or stale quote can misstate a line.
  The declared basis uses the declared figure, so after a large drawdown its
  cap is looser than the percentage suggests.
