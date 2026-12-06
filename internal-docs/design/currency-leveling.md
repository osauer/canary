# Currency leveling (repay a borrowed currency by converting)

Currency leveling proposes FX conversions that repay a currency the account
has borrowed. This page is for anyone changing the planner, its order path or
the bundle commands Desk calls. State at 2026-12-06 10:05 CET: built and on
main since v3.19.0 (branches `currency-auto-level` and `cash-settings` are
merged), off by default. The repository holds no record of a first live
conversion, so assumptions A1 to A7 remain proof pending.

Code: `internal/daemon/proposal_currency_leveling*.go`,
`currency_leveling_*.go`, `internal/rpc/currency_leveling.go`. The record
follows `.agents/docs/risk-policy-contract.md`.

## Contract

- A negative trade-date cash balance is a margin loan. Leveling plans on
  trade-date cash, not settled cash, because a conversion moves trade-date
  cash at the fill and settles two days later; planning on settled cash would
  repeat the conversion.
- A loan is repaid only when it is beyond the band (`trigger_base`). A full
  repayment lands between zero and `cushion_base`; one held to the order cap
  or short of paying cash stops below zero. None lands beyond the cushion.
- Leveling never borrows one currency to repay another. A paying currency
  spends at most its trade-date cash, less working and armed buys, less the
  cushion. A working or armed buy without a price bound keeps its currency
  from paying.
- A currency pays only when its cash rate is below the loan's rate, and every
  conversion must earn back its worst-case cost (commission bound plus
  `max_slippage_bp`) within `payback_days`.
- A repayment's conversions together stay within the order cap in force of
  `[order_limits]`. The next cycle repays the rest.
- There is no shadow mode. Every conversion is a real order that waits for the
  owner's approval. Leveling is never pre-authorised and never queued, so it
  cannot become an automatic money mover.
- A conversion is one order shape: CASH LMT DAY on IDEALPRO, on the pair's
  resolved contract id, without outside-hours. The limit is the live mid moved
  `max_slippage_bp` against the order; a market wider than the bound refuses
  (`fx_spread_beyond_bound`). A delayed, stale, one-sided or crossed quote
  refuses.
- No RPC caller can preview a conversion: the engine attaches the row's terms
  (`rpc.OrderPreviewParams.FX`, `json:"-"`), and a CASH preview without them
  is a bad request. A CASH proposal outside the exception below is refused
  (`unsupported_security_type`).
- The row passes `authority.close_reduce_only` through a typed exception
  (`currencyLevelingReduceException`). At preview, prepare and submit it
  refuses a conversion that could bring in more than its share of the target
  (`conversion_beyond_target`), spend more than its allotment
  (`conversion_funding_short`) or drift from the row's terms
  (`conversion_terms_drift`).
- A working CASH order in either currency, or a Canary CASH send not yet
  acknowledged, holds the row (`conversion_already_working`). A working CASH
  order also makes the cash sweep's commitments unknown.
- Unknown inputs generate nothing: unreadable cash, a ledger older than a
  confirmed fill, an unreadable open-order list or order cap, unreadable
  rates, a ledger without a USD rate, a missing number.
- Pairs are IDEALPRO's conventional majors (`canonicalOrderFXContract`). Any
  other currency holds. The session runs Sunday 17:15 to Friday 17:00 New
  York, closed daily 17:00–17:15; holidays are not modelled and the live-quote
  requirement refuses instead.

## Policy

`[cash.leveling]` in the protection policy file, under the `[cash]` authority.
Values are read from the file only. `canary policy ensure` writes the table,
off, or the missing numbers (`currencyLevelingWrittenDefaults`), and raises
`policy_version`.

| Key | Written | Meaning |
|---|---|---|
| `enabled` | `false` | Off until the owner switches it on. |
| `trigger_base` | 10000.0 | The band: a smaller loan is left alone. |
| `cushion_base` | 250.0 | A repaid loan lands at most here; a payer keeps this much. |
| `max_slippage_bp` | 2.0 | The limit's distance from the live mid, at most 100. |
| `payback_days` | 30 | A conversion must earn back its worst-case cost within this many days (1 to 365). |
| `currency.<CCY>.deliberate_carry` | not written | The currency stays negative on purpose: never repaid, never pays. |

## Owner decisions

- 2026-10-05 21:28 CEST: build currency leveling, off by default.
- 2026-10-05 22:02 CEST, verbatim: "with live I meant: no shadow. Do the real
  thing."
- 2026-10-06 05:44–06:15 CEST, settings: the keys above without
  `payback_days`. Removed for good: `mode`, `min_conversion_base`,
  `max_order_base` (the order cap already bounds every order) and
  `tax_reviewed_at`. Not pre-authorisable. Rows carry the pair's contract id,
  because Desk approves a row only when it names the exact contract.
- 2026-10-06 06:04 CEST: no tax setting in Canary.
- 2026-10-06 06:08 CEST: the sweep and leveling move into the `[cash]` section.
- 2026-10-06 06:38 and 07:11 CEST ("all six confirmed, build it"): the
  several-currency plan below. The six: rates from the statements with no rate
  settings; `payback_days` 30; the band is no longer the smallest conversion;
  the order cap holds a loan's conversions together; a paying currency keeps
  the cushion; several conversions wait for Desk's one-approval card.
- 2026-10-06 18:00 CEST: Desk shows every repayment as one card with one
  approval.
- 2026-10-11 14:07 CEST: the rate shown per currency is the broker's own, from
  the Flex Interest Details (Tiers) section. Leveling's own ranking rates are
  measured blends and every surface labels them as measured.

## Several currencies

The owner's rule of 2026-10-06 06:38 CEST: pay from the currency with the
lowest interest rate, split when no single currency has enough, repay the loan
with the highest net interest cost first, never sell a high-interest currency
to fund a low-interest loan, and ask for one approval per loan. The sweep's
kept cash may be spent.

- Rates come from the broker's daily Flex statements; there are no rate
  settings, so leveling needs Flex reporting on. The loan rate is interest
  charged over the latest 10 statement days with negative settled cash,
  annualised on 365 days; the cash rate is the same over positive days. Only
  the last 180 days count.
- When one side is unobserved, the other stands in, in the direction that
  converts less. When neither is observed, the loan holds and the currency
  does not pay. Without statements the whole plan holds.
- Loans rank by loan rate, highest first. Payers are spent cheapest first.
  Canary compares the combinations of the five cheapest allowed payers and
  takes the one that repays in full and saves most after costs; fewer
  conversions win a tie. If none repays in full it takes the best partial
  one. If nothing pays back, the loan holds with the reason.
- What one loan takes is set aside before the next loan is planned. Each row
  carries its allotment, so rows approved in any order cannot overdraw a
  payer.
- A conversion's quantity is kept while it stays inside its share of the
  band, so a ledger-rate update does not change the row or its revision.

## One approval per loan

- A one-conversion repayment is an ordinary row.
- Several conversions form a bundle. Each conversion refuses a single prepare
  or submit (`conversion_bundle_needs_one_approval`); a plain preview is
  allowed.
- `trade.proposals.prepare_bundle` prepares every conversion and returns one
  private reference. `submit_bundle` refuses a used reference, changed terms
  or an expired review, then records the submission, runs every conversion's
  prepared-submit check with nothing sent, sends them cheapest payer first and
  stops at the first conversion that is not sent.
- A reference is used once. A second call reads
  `prepared_reference_consumed` with no outcome; changed terms read
  `prepared_terms_mismatch`.
- Outcomes come from the order journal: `sent`, `refused`, `not_sent`, or
  `unknown` when the attempt may have reached the broker.
  `prepared_bundle_status` reads them back and sends nothing.
- Desk reaches these only through the CLI: `canary proposals prepare-bundle`,
  `submit-bundle --stdin`, `bundle-status --bundle-ref-stdin`. None is an MCP
  tool or in an agent grant; `submit-bundle` is a broker write.

## Interplay with the cash sweep

The sweep's `no_buy_while_borrowed` reads the lower of trade-date and settled
cash, so its hold releases when the conversion settles. A debit inside
leveling's band but beyond 1 unit keeps the sweep's buys held with nothing
proposed; `canary policy check` names it (`leveling_debit_inside_band`), and
the owner converts by hand, lowers the band or marks the currency deliberate
carry. See [cash-sweep.md](cash-sweep.md).

## Tax note

In a EUR account, selling a held foreign currency within a year can realise a
gain or loss under §23 EStG; repaying from the base currency buys and spends
the currency at once. IBKR withholds no German tax. This is the mechanism, not
advice.

## Assumptions, proof pending: first live conversion

- A1: IDEALPRO commission is 0.2 bp of value, at least USD 2; small orders
  fill as odd lots, about 1 pip worse.
- A2: spot settles T+2 and interest is charged on settled balances.
- A3: the ledger's per-currency CashBalance is trade-date cash.
- A4: contract details carry the pair's contract id and minimum tick; without
  a tick the limit snaps to 0.00001 toward the mid.
- A5: IBKR accepts a CASH LMT DAY order on IDEALPRO through protobuf
  `placeOrder` and answers its WhatIf.
- A6: `InterestAccruals.interestAccrued` is broker credit and debit interest
  only, accrued daily on settled cash; a blended rate ranks well enough.
- A7: IDEALPRO quotes a direct pair for every two currencies the plan pairs.
