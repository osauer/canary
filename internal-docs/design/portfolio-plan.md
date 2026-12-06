# Read-only portfolio planning

`portfolio.plan`, `canary portfolio plan [--json]` and `canary_portfolio_plan`
return one daemon-owned result: the single next action across the existing book
and the accepted watchlist, judged against target bands the owner wrote. Read
this before changing the planner or `internal/risk/portfolio_plan.go`.

State, checked against the code 2026-12-06 10:07 CET: built, read-only. Not
built: unattended portfolio execution, repeated-order budgets, re-entry rules
and recovery, which need a separately specified owner mandate. Not verified
here: how far Desk connects the selected action to its review path.

## Contract

- The result is transient evidence. It reserves no cash, creates no preview or
  confirmation token, keeps no durable plan or queue, and submits nothing.
- It selects at most one action. Later candidates stay desired additions
  (`wait_for_replan`) until a fresh
  plan sees the first action's actual outcome, so independent maximum
  calculations never spend the same cash.
- The mandate grants advisory selection only. An add still needs the
  `stock-entry-v1` admission contract, allocation and order limits, cash
  reserves and settled cash, the Rulebook checks and exact broker fee and margin
  evidence.
- It does not change the SELL AUTO scheduler, widen pre-authorised buckets or
  turn Desk AUTO into trading permission.
- A passive read cannot wake a proposal refresh or the automatic executor.
- The planner never constructs a generic sale and never liquidates a hedge to
  meet a stock target. It builds no option, bond or short order: the only
  action it sizes is a long-stock addition, and any other next action is an
  existing reduction or protection proposal named by key and revision.
- Stocks held or watched without a target are listed as `unassigned`.

## Mandate

The optional `[portfolio_plan]` section of the risk constitution declares
`contract = "target-band-plan-v1"`, `valid_until` and exact-stock `targets`.
Each target supplies `symbol`, a positive `con_id`, `currency`, a distinct
positive `priority`, `lower_pct_nlv`, `target_pct_nlv`, `upper_pct_nlv`,
`limit_price`, `entry_regimes` and a `reason`. Every number is the owner's;
installation writes commented placeholders only. A missing or expired mandate,
or a risk policy that is not active and reviewed, yields a held plan and does
not block existing reduction reviews.

- A band measures the exact long stock's market value over current NLV.
- Below the lower band, a permitted regime admits an addition toward the target.
  Inside the band, hold. Above the upper band, withhold new exposure pending an
  existing reduction review.
- Whole shares are rounded down at the greater of the current mark and the
  owner's limit price. Lower priority numbers are considered first.
- A watchlist entry without an exact identity is unresolved, never a proven
  empty holding.
- One target above its upper band, or one that cannot be evaluated, holds the
  whole plan (`portfolio_target_review`): no other target is sized.

## Sources and selection

- The plan binds one broker session's account and portfolio, the watchlist
  revision, the policy fingerprints, the regime, and the reduction engine's
  exact financial book hash. An old snapshot, an expired proposal generation or
  any changed book holds the plan. A read does not renew source age.
- An existing automatic or queued instruction, a cash-sweep purchase included,
  holds the plan until it resolves (`portfolio_existing_instruction`). Next
  comes the first uncovered reduction or protection row, with its exact key
  and revision; a blocked one holds the plan. Covered alternatives are not
  added together, and a stop contributes no assumed sale proceeds.
- With no unresolved reduction, the first eligible target calls the shared Add
  planner. Its maximum must be proven; otherwise the plan holds and says so. A
  target that needs less than the maximum gets its own fee and margin check at
  that smaller quantity.
- A pending purchase of the same stock must resolve before the target gap is
  filled, so a partial fill never makes the planner buy the rest twice.
- After sizing, every bound source is checked again. A mismatch removes the
  selected action.
- The response's expiry is the mandate's, not a promise that market evidence
  stays current. Every later order preview repeats its own checks.
