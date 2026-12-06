# Cash sweep (idle cash into same-currency bills)

The cash sweep proposes one bill buy when a currency holds idle cash and one
bill sale when its cash falls below the float. This page is for anyone
changing the sweep or its order path. State at 2026-12-06 10:05 CET: built and
on main since v3.15.0 (merge `a0cfeb4c`); the funding-weighted reserve is built
but not commissioned; the ETF fallback is not built.

Code: `internal/daemon/proposal_cash_sweep.go`, `cash_sweep_*.go`,
`order_preview_bond.go`, `internal/rpc/cash_sweep.go`, `pkg/ibkr/bond*.go`,
`internal/risk/cash_sweep_*.go`. The record follows
`.agents/docs/risk-policy-contract.md`.

## Contract

- The sweep judges each currency alone, in that currency, and never converts.
  A borrowed currency is repaid by [currency leveling](currency-leveling.md),
  a separate proposal kind.
- Policy lives in `[cash.sweep]` of the protection policy file, per currency
  in `[cash.sweep.currency.<CCY>]`, and pre-authorisation in
  `[cash] pre_authorised`. Only the owner edits it, with a `policy_version`
  bump. An edit can change numbers or set an instrument to `none`; it cannot
  add an instrument or a conversion. `enabled = false` removes the rows at the
  next refresh; held bills mature to cash.
- The instrument vocabulary is closed: `us_tbill`, `de_bubill`, `fr_btf`,
  `uk_tbill`, `ca_tbill`, `etf`, `none`. Validation refuses an instrument
  outside its currency.
- `cash` is the lower of trade-date cash and broker-observed settled cash.
  Settled cash comes from TWS's per-currency `SettledCashByDate` schedule
  (its lowest balance, admitted only when the schedule ends at current
  trade-date cash), a per-currency ledger observation, or the authenticated
  Web API ledger ([connection contract](../../docs/docs/operate/cash-ledger.md)).
  The journal estimate and the Flex cash projection are diagnostic and never
  admit an order.
- `committed` is working buys at a fixed limit plus authorised queued orders.
  An unauthorised proposal is never a commitment. A working CASH order of
  either side makes every currency's commitments unknown. An unvalued bond
  order or fill, or a buy without an exact durable fee reservation, makes its
  own currency's commitments unknown.
- `free = cash − committed − reserve`. An invest row buys whole order units on
  the bill's size grid; neither face value nor cost at the preview's limit may
  exceed free cash. A redemption sells the nearest maturity to cover the gap
  and is skipped when a held bill pays out first.
- Unknown is never zero. A currency with an unknown input lists no row and
  reads one of `cash_unavailable`, `settlement_unknown`,
  `equivalents_unclassified`, `needs_your_number`, `universe_unavailable`,
  `instrument_unresolved`.
- Every row is an ordinary proposal under every gate, freeze included, and
  always waits the full veto window (`NeverSkipVeto`), also when
  pre-authorised. `mode = "shadow"` (the code default) lists and journals;
  preview and submit refuse a shadow row.
- A sweep buy is a typed exception to the rule that a protection bucket only
  reduces (decision O1); the core's rows and currency leveling have their own.
  The exception is typed and limited to the row's own resolved bill, in the row's
  currency, up to free cash and the order cap (`cashSweepOpenException`,
  `cashSweepBondAdmitted`).
- No RPC caller can author bond terms. The daemon attaches them to a sweep
  row or builds them for a bond named by identifier
  ([bond-orders.md](bond-orders.md)).
- Only the broker's liquid or trading hours authorise a bill order. Missing
  or malformed hours refuse the preview; no weekday session is assumed.
- A bill is ordered only as LMT DAY by contract id on SMART, priced on the
  line's tick from a live two-sided quote. A bond short or flip is refused.

## Owner decisions

| Date | Decision | Where it lives |
|---|---|---|
| 2026-09-30 09:10 CEST | S1 instruments, S2 bucket and authority, S3 band numbers, S4 reserve accounting, S5 assumptions and tax, S6 phases. | `protectionCashSweepPolicy` |
| 2026-09-30 09:30 CEST | O1: the typed buy exception above. O2: `min_maturity_days` 28, rungs spread evenly to `max_maturity_days`. O3: the EUR ETF fallback has no default symbol. O5: `max_order_notional` has no default. O6: `keep_cash` 5,000 per currency (no compiled default; `policy ensure` writes it). O7: USD balance as FX exposure is out of scope. | `defaultCashSweepCurrency`, `cashSweepWrittenDefaults`, `missingNumbers` |
| 2026-09-30 12:35 CEST | P1, verbatim: "no shadow, armed. Human need to approve anyway. Do all follow-ups." The owner's approval is the last line, so the tax review is advisory (replaces O4): an unset `tax_reviewed_at` adds a detail line and blocks nothing. `mode = "active"` and `cash_sweep` under `pre_authorised` stay the owner's lines to write. | `cashSweepRow` |
| 2026-09-30 12:45 CEST | The order path may be built. | Phase B order path |
| 2026-09-30 15:25, 15:45 CEST | Reviewer: the unit check against the broker (A9). | `cash_sweep_orders.go` |
| 2026-10-01, 2026-10-02 | One fixed-quantity broker preview per order; fees reserve cash and never resize the quantity; `min_net_gain` is advice. | `[cash.sweep]` |
| 2026-10-02 | Canary maintains each bill market's settlement route; a currency table may override it. | `cash_sweep_calendars.go`; `settlement_exchange`, `settlement_days`, `settlement_valid_through` |
| 2026-10-02 | Use existing USD cash; never propose a EUR-to-USD conversion. One EUR-equivalent cushion across currencies, default 10,000. Funding allocation is delegated to engineering. | `currency_priority`, `reserve_cushion_eur` |
| 2026-10-05 18:35 CEST | Sizes scale with the book and every sizing number is read from the policy file only. | `reserve_floor_base`, `reserve_pct_nlv`, `min_order_notional`, `max_order_notional`, `max_order_pct_nlv`, `bills_exempt_from_trading_max_notional` |
| 2026-10-05 21:24 CEST | No bill buys in any currency while a currency is borrowed. The rule is categorical; no rate comparison. | `no_buy_while_borrowed` |
| 2026-10-06 06:08 CEST | The sweep moves to `[cash.sweep]` under the `[cash]` authority. Canary still reads `[buckets.cash_sweep]`; `canary policy ensure` moves it. | `protection_policy.go` |
| 2026-10-06 08:22 CEST | Buy amounts round down and redemption targets round up to a base-currency step, so a moving NLV does not restart veto windows. | `order_step_base` (0 means no grid) |
| 2026-10-11 14:07 CEST | Cash credit and debit rates are the broker's live rates, read from the Flex "Interest Details (Tiers)" section. `cash_interest_rate_upper` and `cash_interest_valid_through` are retired; `canary policy check` names them. | `flex_interest_tiers` |
| 2026-10-23 13:16 CEST | A buy whose conservative benefit over cash is at or below zero is blocked (`cash_sweep_no_net_gain`). An unavailable estimate and `min_net_gain` stay advisory. | `rpc.CashSweepBlockerNoNetGain` |
| 2026-10-23 16:30 CEST | Among listed bills inside the maturity window the sweep buys the one with the highest conservative benefit; the ladder rung only breaks ties; with none above zero the currency holds. The owner set the EUR window to 28–120 days in the policy file. | `cash_sweep_bills.go` |
| 2026-10-23 18:14 CEST | The last accepted WhatIf's fee per face is kept per currency and instrument across restarts. | daemon.db `cash_sweep_fee_rates` |

Compiled per-currency defaults are in `defaultCashSweepCurrency`
(maturity 28–91 days, EUR to 182, four rungs). The sizing numbers have no
compiled default: a missing one holds the sweep at `needs_your_number`, and
`canary policy ensure` writes the owner-approved values
(`cashSweepWrittenDefaults`), backs the file up and raises `policy_version`.
`min_tranche` is retired: still read, never written.

## Reserve and sizing

- Reserve = max(`reserve_floor_base`, `reserve_pct_nlv` % of NLV, planned
  needs), held in base first. `keep_cash` stays each currency's settlement
  float. A base shortfall is kept in the other currencies before they invest
  and never makes them sell. Unknown base cash holds the other currencies'
  buys; a percentage with unreadable NLV holds every currency, sales included.
  Liquidity restoration precedes investment within sweep rows.
- Planned needs are 0 today with a stated reason: no record of an approved
  exercise or announced withdrawal exists (`cashSweepPlannedNeeds` is the
  seam).
- A buy lies between `min_order_notional` and
  max(`max_order_notional`, `max_order_pct_nlv` % of NLV). A redemption sells
  the gap and is not held to the minimum. A redemption is held to the same
  cap; the next cycle sells the rest.
- Benefit estimate: par redemption, less entry at max(limit, live ask), less
  the reserved maximum fee, less cash interest forgone at the broker's credit
  rate. Without a rate the estimate is unavailable and blocks nothing.
- Borrowing: a balance below −1 unit of a currency's own money is borrowed.
  With `no_buy_while_borrowed = true` (what `policy ensure` writes), borrowed
  or unknown holds every invest row (`currency_borrowed`,
  `borrowing_unknown`); the row stays listed and blocked. Redemptions are
  never held.
- Settlement routes: USD bills SMART T+1 on Federal Reserve payment days; EUR
  bills SMART T+2 on TARGET days, T+1 for trades from 11 October 2027
  (Regulation (EU) 2025/2075). Calendar coverage is 2026–2028; outside it the
  currency holds. GBP and CAD have no calendar or route and hold.

## Funding-weighted reserve (built, not commissioned)

Writing `currency_priority` or `reserve_cushion_eur` opts into a reserve that
allocates one EUR cushion across currencies by verified funding need
(`internal/risk/cash_sweep_reserve.go`). No production code supplies
`FundingEvidence`, so the opt-in reads `reserve_calibration_required` and
emits no proposals. A file without either key keeps its behaviour and
fingerprint.

- Every currency's reserve must be funded from broker-settled cash before any
  opt-in buy. Cash elsewhere, a forecast sale or a bill's collateral value
  never clears a deficit. Future bill sales, protective-option exercise,
  borrowing and FX conversions create no funding credit.
- A zero cushion is an explicit owner choice, never inferred. EUR valuation needs an EUR-base account; another base holds.
- The funding observer and the frozen 1, 2 and 5 session studies
  (`internal/risk/cash_sweep_observer.go`; `go test ./internal/risk -run
  CashSweepFrozen`) are partial evidence. They cannot create
  `FundingEvidence`, `NAVFloorPassed` or `MarginPassed`. The study numbers are
  experiments, not policy.
- Each changed planning decision is appended to daemon.db as
  `cash_sweep_decision`. It is a planning receipt, never a claim that an order
  was sent. An audit write failure holds every opt-in proposal.

Open before commissioning: exact option deliverables and settlement deadlines,
settled-share availability, dated rate, dividend and FX inputs, measured exit
capacity, a stressed-margin bound (current margin or one WhatIf is not one),
and overlap reconciliation with working orders. These are implementation work.
Two questions are open: whether a documented conservative margin model,
checked against broker observations, can stand in for a broker stress-margin
number (a P/L report must not be relabelled as stress-margin evidence); and
whether a missing source may be bounded conservatively (no coverage credit for
settled shares, no exercise credit for long options) instead of blocking every
study.
One owner decision is pending and is asked only when the sources are wired:
acceptance of a concrete shock envelope and exit horizon, if the Rulebook
cannot supply it. Do not ask for a general permission to activate.

## Phase B

Phase B is the broker half: bill and bond contract details, quotes, held-bill
classification, bill selection and the order path. It landed with merge
`a0cfeb4c`.

- USD bill universe: TreasuryDirect's public bill list, read daily, kept in
  daemon.db (`cash_sweep_us_bill_universe_v1`), served up to 48 hours.
- EUR, GBP, CAD universe: the owner's `isins` per currency. `canary policy
  check` warns `sweep_nothing_to_buy` when a non-US bill currency lists none.
- A held bill is a cash equivalent when its issuer is a vocabulary issuer of
  the currency (A6) and it has at most 397 days left. An unresolved holding
  makes the currency `equivalents_unclassified`.
- `canary market --symbol <ISIN|CUSIP> --type BILL|BOND [--json]` runs the
  same lookup the sweep uses; `--json` lists every request form and frame.

### Phase B order path

- An invest row's key binds the bill's contract id; a different bill or a
  changed order is a new row with a new notice and a full veto window.
- The preview re-reads the line by contract id on its own session, refuses a
  closed session before any quote (`market_closed`), prices the limit (buy at
  the mid rounded down, never below the bid; sell at the mid rounded up, never
  above the ask), then runs one WhatIf. Every existing gate still decides.
- Unit check, for an invest preview: the WhatIf's initial-margin change divided by the order's
  expected value must lie in [0.005, 1.2]. Outside it the preview reads
  `bill_unit_mismatch` and latches the instrument until a clean preview. The
  latch is daemon memory.
- An order working for the same bill and side, or one sent and not yet
  acknowledged, holds the preview.
- A pre-authorised row is due at the session open plus five minutes, after the
  full window. An automatic order never exceeds the quantity in its notice.

## Broker assumptions

Each is an assumption to verify, never a fact. Constants are in
`cashSweepInstrumentConventions` (`cash_sweep_instruments.go`).

- A1: IBKR pays about benchmark − 0.5% above 10,000 per currency. Superseded
  for the estimate by the Flex tier rates.
- A2: bill initial margin about 1%, ETF 25–50%.
- A3: German tax measures bill rolls in EUR; the FX component is taxable.
- A4: `$LEDGER` CashBalance is trade-date cash (stands), and `$LEDGER` also
  carries settled cash per currency (refuted; see F2).
- A5: quantity unit and price convention per instrument. `us_tbill`,
  `de_bubill`, `fr_btf`: one unit is 1,000 of face. `uk_tbill`, `ca_tbill`:
  one unit is 1 of face (unproven). Prices are per 100 of face.
- A6: a held bill's issuer is read from its identifier (US Treasury bill CUSIP
  prefixes 912794–912797, else the ISIN's country).
- A7: a bill is asked with the identifier as the symbol; bond prices arrive
  per 100 of face and yields in percent, with no generic ticks.
- A8: contract details carry minimum size, size increment, minimum tick and
  hours.
- A9: the WhatIf for a bill buy reports an initial-margin change of about 0.01
  of value in a margin account and about 1.0 in a cash account.
- A10: US bills are secType `BILL`; other bills are asked as BILL, then BOND,
  and the row records which resolved.

## Post-install proof

The proof is read-only apart from one WhatIf; nothing is submitted. Record
only public bill identifiers, never an account id, balance or order reference.

1. `canary market --symbol <CUSIP> --type BILL --json` for a US bill 28–91
   days out: one BILL line with a live quote. Passed 2026-09-30.
2. The same for one listed bill of every other declared currency; record
   `sec_type`. Bubill resolved as BILL (F5).
3. `canary positions --json`: every held bill or bond is in `bonds` with class
   and maturity, none `unresolved`.
4. `canary account --json`: `settled_cash_schedule` reads `admitted` per
   currency. Answered 2026-10-02 (F2).
5. Outside the session a row reads `market_closed` or
   `fresh_bill_quote_required`.
6. `canary proposals preview KEY REVISION` for one invest row: accepted, a
   WhatIf verdict, margin ratio near 0.01. Do not submit.
7. `min_size`, `size_increment` and `min_tick` from step 1 equal the draft's.
   Done for the Bubill (F5).
8. The row's `cash_sweep.session.source` is `liquid_hours` or `trading_hours`.

Steps 3, 5, 6 and 7 for USD, and 8, have no recorded result in the repository.

Findings:

- F1 (2026-09-30): a US bill asked by `secIdType` CUSIP reads IBKR code 200.
  The identifier is asked as the symbol first.
- F2 (2026-09-30, 2026-10-02): `$LEDGER:ALL` carries no per-currency settled
  cash, and the bare `SettledCash` tag is one account-level figure. TWS sends
  `SettledCashByDate` per currency on the full account-value stream; that is
  the source. The BASE row is never a currency's settled cash.
- F3 (2026-09-30): a US bill asked as BOND finds nothing; it is BILL (A10).
- F4 (2026-09-30): IBKR may send a bond frame with few fields populated. A
  frame is a line when its identity decodes; a missing maturity or currency is
  a named gap, and the sweep still refuses a line without a maturity or size
  rules. Every frame answering a bond request is logged and returned in
  `attempts`.
- F5 (2026-10-23 12:40 CEST): IBKR counts EUR bills in units of 1,000 EUR
  face, as US bills. `de_bubill` and `fr_btf` use `face_1000`; the BTF follows
  the Bubill unproven. EUR BOND lines named by identifier keep `face_1`, which
  this evidence does not reach.

## Not built or open

- ETF fallback: no ETF resolution by contract id. A failed bill search keeps
  cash and retries.
- A spread limit for bills: no policy number exists; one needs an owner
  decision.
- A comparison of the margin rate with the bill yield (the borrowing rule is
  categorical by decision).
- GBP and CAD settlement routes and unit proof.
- A queue path for opening buys.
- Funding-reserve commissioning, above.
