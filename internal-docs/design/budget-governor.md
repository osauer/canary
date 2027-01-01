# Budget governor (options premium at risk, reduce by rule)

The budget governor watches the premium the book has at risk in long options.
When that premium is above a budget, it proposes selling options to close or
reduce lines, and it picks the lines by rule.

The governor is a proposal bucket, `[buckets.budget_reduction]`, in the
protection policy file. The embedded default has no such bucket, so the
governor is off until the owner writes its table into that file. The code is
in `internal/daemon/premiumbudget`.

## Contract

- Every row is a SELL of a long option. It reduces the line or closes it.
- The governor never selects a protection leg. A protection leg is a leg
  that Canary's own reading of the option's purpose calls protection
  ([option-exit-policy.md](option-exit-policy.md), "Purpose: directional or
  hedge"), or an option that covers a stock position.
- A long put on a symbol in the Rulebook's `hedge_symbols` follows the role
  measured for it against the whole book
  ([option-exit-policy.md](option-exit-policy.md)):
  - measured as protection, it is never selected;
  - not measured, it is left out and counted;
  - measured as directional, it is a line like any other.

  Selling such a put is never automatic, and its preview measures the role
  again.
- A leg of a multi-leg unit is measured but never trimmed alone
  (`strategy_workflow_required`). A stale mark blocks its order
  (`fresh_option_quote_required`).
- A missing value (nil) means unavailable, never zero.
- The governor places nothing. In `mode = "shadow"`, the default, it lists
  rows that preview and submit refuse (`shadow_mode`). In `mode = "active"`
  the rows become ordinary proposals, and every gate applies to them.
- Canary sends a row by itself on two paths only:
  - the pre-authorisation scheduler, when the bucket is listed under
    `[authority].pre_authorised` and the device-confirmed standing authority
    is in force;
  - an owner-signed queued authorisation for the open
    ([queued-authorisations.md](queued-authorisations.md)).
- Every row sets `never_skip_veto`, so it waits the full veto window (the
  time the owner has to cancel it) even while the drawdown brake is latched.
  The reason: a reduction to budget sells premium the owner chose to hold.
- The code carries no cap that takes effect. Until the owner writes the
  numbers, the status is `needs_your_number`.

## Owner decisions

- D1: the risk constitution's floor and its declared risk capital stand as
  written.
- D3: automation only reduces. Canary places the protective orders it already
  proposes: GTC trailing stops on uncovered stock and ETF lines, option loss
  exits and, while the brake is latched, reductions back to budget. A phone
  notice comes first, then a thirty-minute veto. These are built as the
  pre-authorised buckets.
- D4: total premium at risk is at most 40% of the declared risk capital, and
  at most 15% per line. These caps are proposals. The owner confirms them by
  writing them into the policy file, under the keys
  `premium_at_risk_pct_of_risk_capital` and `per_line_pct_of_risk_capital`.
  The code carries no default that acts. The proposal's third number, 20% new
  premium per calendar month, is not built.
- Shipping a release that contains the governor does not approve activating
  it. The owner activates it by writing the table and the mode.
- Exposure is limited relative to cash at all times, not only after a
  drawdown (`basis = "rulebook"`).
- Lines are chosen by the ranking below. Selling the largest loss first is
  exit discipline, not a way to choose what to sell.
- Under Rulebook amendment 17 the cash reserve is retired, and the total pass
  (the sale across the whole book, see Ranking) reads the Rulebook's premium
  budget.
- The configured `mode` is the only switch. No separate review gate stands
  beside it, because a human approves the trades anyway.
- The later send time after the open under confirmed stress (see Ranking)
  covers discretionary-scale rows only.
- Each order is also sized with the same test the order gate applies.

## Basis

The basis decides what the caps are measured against. There are two.

- `declared_risk_capital` (the default) applies the two percentage keys to
  `capital.declared_risk_capital` in the risk constitution, not to NLV (the
  account's net liquidation value) or effective risk capital. It acts only
  while the drawdown block tier is latched or breached. Otherwise the status
  says why: `constitution_unapproved`, `not_latched`, `currency_mismatch`
  or `unmeasurable`. `enforcement_shadow` is no longer set, because the
  constitution's shadow enforcement class is retired.
- `rulebook` uses the Rulebook's limits as shares of NLV. A line is cut to
  `option_line_act_pct`. When the book's premium at risk reaches
  `premium_budget_act_pct` for the regime set in force, lines are sold until
  it is back at that set's `premium_budget_watch_pct`. This basis waits for no
  brake, and the two percentage keys must be absent. By default the act level
  is the same in every regime set, so a rise in volatility alone starts no
  sale. Once the act level is reached under confirmed stress, the cut goes to
  the stress watch level.
- Under `rulebook`, an active governor can sell against Canary's default
  limits. The Rulebook file's review state is advisory: the status shows
  `rulebook_review`, and every row names it when the file is not a reviewed
  owner file.

## Ranking

The per-line pass runs first, in whole contracts. Then the total pass sells
whole contracts in this order, on both bases:

1. Rulebook rules relieved, most first. These are the open watch or act rows
   of rules 1, 2, 4, 5, 13, 16 and 18 on which the line or its issuer is a
   measured offender, read from the Rulebook result the daemon holds. An
   order message takes nothing from that result; a changed book does. With
   the Rulebook switched off the ranking starts at step 2, and the status
   says `ranking_without_rulebook`.
2. Time-value share, highest first; unknown last.
3. Unrealised loss, largest first; then line value; then contract id.

Held sales fail closed:

- While the Rulebook is on and no result ranks the lines (after a start, a
  fill or a lost session), the total pass chooses no line. The standing rows
  stay, held: preview and every submission refuse them
  (`budget_sizing_held`), and their veto windows keep running. The governor
  asks for a new check, and its arrival refreshes the rows. A result whose
  ranking rules are all unknown counts as none.
- A sale that only the per-line pass asks for needs no ranking and is not
  held.
- A budget sale smaller than the mandate's held sale of the same contract is
  held with it while no verdict measures the book. A verdict that reads
  `unknown` releases it, so an unmeasurable mandate never stops a reduction
  to budget.
- The mandate's own measured sale is never held for a missing Rulebook
  result. It can stand alone until the larger budget sale returns.

Each order is limited further:

- `max_order_notional` caps one order. The rest waits for the next cycle.
- An order is also held to the `[order_limits]` cap and to
  `max_option_contracts`, unless the gate passes it as a delta-reducing exit.
  No cap is lifted.

Ignoring a row, or locking its holding, takes its line out of the ranking. The
line still counts in the total.

Under confirmed stress, discretionary option rows are sent no earlier than
30 minutes after the open, instead of 15. Stops and loss exits keep 15. The
offsets are compiled in `internal/daemon/proposal_readiness.go`.

## Change control and accepted risk

- To change a cap, the mode or the bucket, the owner edits the protection
  policy file and bumps `policy_version`. An exception can only make the
  governor propose less.
- Caps are measured on marks, so a wide or stale quote can misstate a line.
- The declared basis uses the declared figure. After a large drawdown its cap
  is therefore looser than the percentage suggests.
