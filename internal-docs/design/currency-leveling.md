# Currency leveling (repay a borrowed currency by converting)

When the account holds a negative cash balance in a currency, it has borrowed
that currency. Currency leveling proposes FX conversions that repay the loan
from the cash of other currencies, when the saving in interest earns back the
cost of converting. Nothing converts without the owner's approval.

Leveling is off by default. Its broker assumptions A1 to A7 are
`proof pending: first live conversion`.

Code: `internal/daemon/leveling` (the plan), `proposal_currency_leveling*.go`
and `currency_leveling_*.go` (its inputs, rows and order checks), `cashinterest` (the rates),
`policyfiles/currency_leveling.go` (the settings)
and `internal/rpc/currency_leveling.go`. Authority and policy rules are in the
root [AGENTS.md](../../AGENTS.md).

## Contract

### What counts as a loan

- A negative trade-date cash balance is a margin loan.
- Leveling plans on trade-date cash, not settled cash. A conversion moves
  trade-date cash at the fill and settles two days later, so planning on
  settled cash would repeat the conversion.

### How much is repaid

- A loan is repaid only when it is beyond the band (`trigger_base`). A
  smaller loan is left alone.
- A full repayment leaves the balance between zero and `cushion_base`.
- A repayment held back by the order cap, or short of paying cash, stops
  below zero.
- No repayment goes beyond the cushion.

### Who pays

- Leveling never borrows one currency to repay another.
- A paying currency spends at most its trade-date cash, less its working and
  [armed](../../docs/docs/understand/glossary.md) buys, less the cushion.
- A working or armed buy without a price bound stops its currency from
  paying.
- A currency pays only when its cash rate is below the loan's rate.
- Every conversion must earn back its worst-case cost within `payback_days`.
  The worst-case cost is the commission bound plus `max_slippage_bp` (in basis
  points, hundredths of a percent).
- All the conversions of one repayment together stay within the order cap in
  force from `[order_limits]`. The next cycle repays the rest.

### Approval

- There is no shadow mode. Every conversion is a real order that waits for
  the owner's approval.
- Leveling is never pre-authorised and never queued, so it cannot become an
  automatic money mover.

### The order

- A conversion has one order shape: a currency (CASH) limit order good for
  the day (LMT DAY) on IDEALPRO, IBKR's currency market. It uses the pair's
  resolved contract id and never sets the outside-regular-hours flag
  (`OutsideRTH`).
- The limit is the live mid moved `max_slippage_bp` against the order.
- A market wider than that bound is refused (`fx_spread_beyond_bound`).
- A conversion is refused on a delayed, stale, one-sided or crossed quote.
- No RPC caller can preview a conversion. The engine attaches the row's
  terms itself (`rpc.OrderPreviewParams.FX`, `json:"-"`). A CASH preview
  without them is a bad request.
- A CASH proposal outside the exception below is refused
  (`unsupported_security_type`).

### The reduce-only exception

A leveling row passes `authority.close_reduce_only` through a typed
exception, `currencyLevelingReduceException`. At preview, prepare and submit,
a conversion is refused if it could:

- bring in more than its share of the target (`conversion_beyond_target`),
- spend more than its allotment (`conversion_funding_short`), or
- drift from the row's terms (`conversion_terms_drift`).

### Holds

- A working CASH order in either currency holds the row
  (`conversion_already_working`). So does a CASH order Canary sent that the
  broker has not yet acknowledged.
- A working CASH order also makes the cash sweep's commitments unknown.
- Unknown inputs generate nothing. These count as unknown: unreadable cash, a
  ledger older than a confirmed fill, an unreadable open-order list or order
  cap, unreadable rates, a ledger without a USD rate, and a missing number.

### Pairs and session

- Pairs are IDEALPRO's conventional majors (`fxrates.MajorPair`). Any
  other currency holds.
- The session runs from Sunday 17:15 to Friday 17:00 New York time. It is
  closed daily 17:00–17:15.
- Holidays are not modelled. On a holiday the live-quote requirement refuses
  instead.

## Policy

The settings are in `[cash.leveling]` of the protection policy file, under
the `[cash]` authority. Values are read from the file only.
`canary policy ensure` writes the table, switched off, or fills in the
missing numbers (`policyfiles.LevelingWrittenDefaults`). It then raises
`policy_version`.

| Key | Written | Meaning |
|---|---|---|
| `enabled` | `false` | Off until the owner switches it on. |
| `trigger_base` | 10000.0 | The band. A smaller loan is left alone. |
| `cushion_base` | 250.0 | A repaid loan lands at most this far above zero, and a paying currency keeps this much. |
| `max_slippage_bp` | 2.0 | How far the limit sits from the live mid. At most 100. |
| `payback_days` | 30 | A conversion must earn back its worst-case cost within this many days (1 to 365). |
| `currency.<CCY>.deliberate_carry` | not written | The currency stays negative on purpose. It is never repaid and never pays. |

## Owner decisions

- Currency leveling is off by default and has no shadow mode.
- The settings are the keys above.
- These keys are removed for good: `mode`, `min_conversion_base`,
  `max_order_base` (the order cap already bounds every order) and
  `tax_reviewed_at`.
- Leveling cannot be pre-authorised.
- Rows carry the pair's contract id, because Desk (the owner's separate
  console, which drives Canary) approves a row only when it names the exact
  contract.
- Canary has no tax setting.
- The sweep and leveling both live in the `[cash]` section.
- The plan for several currencies, below, rests on six points:
  1. Rates come from the statements, and there are no rate settings.
  2. `payback_days` is 30.
  3. The band is not the smallest conversion.
  4. The order cap holds a loan's conversions together.
  5. A paying currency keeps the cushion.
  6. Several conversions wait for Desk's one-approval card.
- Desk shows every repayment as one card with one approval.
- The rate shown for each currency is the broker's own, from the Flex
  Interest Details (Tiers) section. The rates leveling uses for ranking are
  measured blends, and every surface labels them as measured.

## Several currencies

The owner's rule has five parts:

- Pay from the currency with the lowest interest rate.
- Split the repayment when no single currency has enough.
- Repay the loan with the highest net interest cost first.
- Never sell a high-interest currency to fund a low-interest loan.
- Ask for one approval per loan.

The cash the sweep keeps may be spent.

### Rates

- Rates come from the broker's daily Flex statements (IBKR's configurable
  account reports). There are no rate
  settings, so leveling needs Flex reporting switched on.
- The loan rate is the interest charged over the latest 10 statement days
  with negative settled cash, annualised on 365 days. The cash rate is worked
  out the same way over days with positive settled cash. Only the last 180
  days count.
- When one of the two rates has not been observed, the other stands in for
  it, in whichever direction converts less.
- When neither is observed, the loan holds and the currency does not pay.
- Without statements, the whole plan holds.

### Choosing payers

- Loans are ranked by loan rate, highest first.
- Payers are spent cheapest first.
- Canary compares the combinations of the five cheapest allowed payers. It
  takes the one that repays in full and saves the most after costs. If two
  tie, the one with fewer conversions wins.
- If no combination repays in full, Canary takes the best partial one.
- If nothing pays back, the loan holds, and the reason is given.
- What one loan takes is set aside before the next loan is planned. Each row
  carries its allotment, so rows approved in any order cannot overdraw a
  payer.
- A conversion keeps its quantity as long as it stays inside its share of the
  band. An update to the ledger rate therefore does not change the row or its
  revision.

## One approval per loan

- A repayment with one conversion is an ordinary row.
- Several conversions form a bundle. Each conversion in a bundle refuses a
  prepare or submit on its own (`conversion_bundle_needs_one_approval`). A
  plain preview is allowed.
- `trade.proposals.prepare_bundle` prepares every conversion and returns one
  private reference.
- `submit_bundle` refuses a used reference, changed terms or an expired
  review. Otherwise it records the submission, then runs every conversion's
  prepared-submit check with nothing sent. It then sends the conversions,
  cheapest payer first, and stops at the first one that is not sent.
- A reference is used once. A second call reads
  `prepared_reference_consumed` and has no outcome. Changed terms read
  `prepared_terms_mismatch`.
- Outcomes come from the order journal: `sent`, `refused`, `not_sent`, or
  `unknown` when the attempt may have reached the broker.
  `prepared_bundle_status` reads them back and sends nothing.
- Desk reaches these only through the CLI: `canary proposals prepare-bundle`,
  `submit-bundle --stdin` and `bundle-status --bundle-ref-stdin`. None of them
  is an MCP tool or part of an agent grant. `submit-bundle` is a broker
  write.

## Interplay with the cash sweep

The sweep's `no_buy_while_borrowed` reads the lower of trade-date and settled
cash. Its hold therefore lifts when the conversion settles.

A debit can sit inside leveling's band but still be beyond 1 unit of the
currency. Then the sweep's buys stay held, and nothing is proposed.
`canary policy check` names this case (`leveling_debit_inside_band`). The
owner then converts by hand, lowers the band or marks the currency as
deliberate carry. See [cash-sweep.md](cash-sweep.md).

## Tax note

In a EUR account, selling a held foreign currency within a year can
realise a gain or loss under §23 EStG. Repaying from the base currency buys
the currency and spends it at once. IBKR withholds no German tax. This
describes the mechanism; it is not advice.

## Assumptions, proof pending: first live conversion

- A1: IDEALPRO commission is 0.2 bp of value, at least USD 2. Small orders
  fill as odd lots, about 1 pip worse.
- A2: spot settles T+2, and interest is charged on settled balances.
- A3: the ledger's per-currency CashBalance is trade-date cash.
- A4: contract details carry the pair's contract id and minimum tick. Without
  a tick, the limit snaps to 0.00001 toward the mid.
- A5: IBKR accepts a CASH LMT DAY order on IDEALPRO through protobuf
  `placeOrder`, and answers its WhatIf.
- A6: `InterestAccruals.interestAccrued` is broker credit and debit interest
  only, accrued daily on settled cash. A blended rate ranks well enough.
- A7: IDEALPRO quotes a direct pair for every two currencies the plan pairs.
