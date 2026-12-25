# Cash sweep (idle cash into same-currency bills)

The cash sweep puts a currency's idle cash into short-dated bills of
that same currency. When a currency holds idle cash, it proposes one bill
buy. When a currency's cash falls below its float (the cash it keeps for
settlement, `keep_cash`), it proposes one bill sale.

The funding-weighted reserve is built but not commissioned: it is not in use
yet. The ETF fallback is not built.

Code: `internal/daemon/cashplan` (the plan), `proposal_cash_sweep.go` and
`cash_sweep_*.go` (its inputs, rows and order checks), `cashinterest`, `bondline`,
`order_preview_bond.go`, `policyfiles/protection.go` (the settings),
`internal/rpc/cash_sweep.go`, `pkg/ibkr/bond*.go` and
`internal/risk/cash_sweep_*.go`. Authority and policy rules are in the root
[AGENTS.md](../../AGENTS.md).

## Contract

### One currency at a time

- The sweep judges each currency on its own, in that currency. It never
  converts.
- A borrowed currency is repaid by [currency leveling](currency-leveling.md),
  which is a separate kind of proposal.

### Policy

- The policy lives in the protection policy file: `[cash.sweep]` for the
  sweep, `[cash.sweep.currency.<CCY>]` for each currency, and
  `[cash] pre_authorised` for pre-authorisation.
- Only the owner edits it, and each edit bumps `policy_version`.
- An edit can change numbers or set an instrument to `none`. It cannot add an
  instrument or a conversion.
- `enabled = false` removes the rows at the next refresh. Bills already held
  mature to cash.
- The instrument vocabulary (the list of allowed instruments) is closed:
  `us_tbill`, `de_bubill`, `fr_btf`, `uk_tbill`, `ca_tbill`, `etf`, `none`.
  Validation refuses an instrument outside its currency.

### Cash, commitments and free cash

- `cash` is the lower of trade-date cash and settled cash as the broker
  reports it.
- Settled cash comes from one of three sources:
  - The per-currency `SettledCashByDate` schedule from TWS (Trader
    Workstation, IBKR's desktop trading app). Canary takes its lowest
    balance, and uses it only when the schedule ends at the current
    trade-date cash.
  - A per-currency ledger observation.
  - The authenticated Web API ledger
    ([connection contract](../../docs/docs/operate/cash-ledger.md)).
- The journal estimate and the Flex cash projection (built from IBKR's Flex
  statements) are for diagnosis only. They never let an order through.
- `committed` is working buys at a fixed limit, plus authorised queued
  orders. An unauthorised proposal is never a commitment.
- A working currency conversion (a CASH order) on either side makes every
  currency's commitments unknown.
- An unvalued bond order or fill makes its own currency's commitments
  unknown. So does a buy without an exact, durable fee reservation.
- `free = cash − committed − reserve`.
- An invest row buys whole order units on the bill's size grid. Neither the
  face value nor the cost at the preview's limit may exceed free cash.
- A redemption sells the nearest maturity to cover the gap. It is skipped
  when a held bill pays out first.

### Unknown is never zero

Unknown is never zero. A currency with an unknown input lists no row, and
reads one of these instead: `cash_unavailable`, `settlement_unknown`,
`equivalents_unclassified`, `needs_your_number`, `universe_unavailable`,
`instrument_unresolved`.

### Gates and approval

- Every row is an ordinary proposal under every gate, the freeze included.
- Every row always waits the full
  [veto window](../../docs/docs/understand/glossary.md) (`NeverSkipVeto`),
  even when it is pre-authorised.
- `mode = "shadow"` is the code default. In shadow mode the sweep lists and
  journals its rows, and preview and submit refuse them.
- A protection bucket (one kind of protective proposal, such as a trailing
  stop) only reduces. A sweep buy is a typed exception to that rule (decision
  O1). The rows of the [core sleeve](core-sleeve.md) and currency leveling
  have their own exceptions.
- The sweep's exception is limited to the row's own resolved bill, in the
  row's currency, up to free cash and the order cap
  (`cashSweepOpenException`, `cashSweepBondAdmitted`).
- No RPC caller can supply bond terms. The daemon attaches them to a sweep
  row, or builds them for a bond named by identifier
  ([bond-orders.md](bond-orders.md)).

### The order

- Only the broker's liquid or trading hours authorise a bill order. Missing
  or malformed hours refuse the preview. No weekday session is assumed.
- A bill is ordered only as a limit order good for the day (LMT DAY), by
  contract id, on SMART. The price is
  set on the line's tick from a live two-sided quote.
- A bond short or flip is refused.

## Owner decisions

| Decision | Where it lives |
|---|---|
| S1 instruments, S2 bucket and authority, S3 band numbers, S4 reserve accounting, S5 assumptions and tax, S6 phases. | `policyfiles.CashSweep` |
| O1: the typed buy exception above. O2: `min_maturity_days` is 28, and rungs are spread evenly up to `max_maturity_days`. O3: the EUR ETF fallback has no default symbol. O5: `max_order_notional` has no default. O6: `keep_cash` is 5,000 per currency; there is no compiled default, and `policy ensure` writes it. O7: a USD balance as FX exposure is out of scope. | `policyfiles.DefaultSweepCurrency`, `SweepWrittenDefaults`, `MissingNumbers` |
| P1 (replaces O4): the owner's approval is the last line, so the tax review is advisory. An unset `tax_reviewed_at` adds a detail line and blocks nothing. Writing `mode = "active"` and `cash_sweep` under `pre_authorised` stays the owner's job. | `cashSweepRow` |
| The unit check against the broker (A9). | `cash_sweep_orders.go` |
| One broker preview per order, at a fixed quantity. Fees reserve cash and never change the quantity. `min_net_gain` is advice. | `[cash.sweep]` |
| Canary maintains the settlement route for each bill market. A currency table may override it. | `cashplan/routes.go`; `settlement_exchange`, `settlement_days`, `settlement_valid_through` |
| Use existing USD cash. Never propose a EUR-to-USD conversion. Keep one EUR-equivalent cushion across all currencies, default 10,000. The owner left how funding is allocated to engineering. | `currency_priority`, `reserve_cushion_eur` |
| Sizes scale with the book. Every sizing number is read from the policy file only. | `reserve_floor_base`, `reserve_pct_nlv`, `min_order_notional`, `max_order_notional`, `max_order_pct_nlv`, `bills_exempt_from_trading_max_notional` |
| No bill buys in any currency while any currency is borrowed. The rule is categorical; it compares no rates. | `no_buy_while_borrowed` |
| The sweep's policy moves to `[cash.sweep]`, under the `[cash]` authority. Canary still reads `[buckets.cash_sweep]`, and `canary policy ensure` moves it. | `policyfiles/protection.go` |
| Buy amounts round down, and redemption targets round up, to a step in the base currency. A moving net liquidation value (NLV, the account's value in base currency) then does not restart veto windows. | `order_step_base` (0 means no grid) |
| Cash credit and debit rates are the broker's live rates, read from the Flex "Interest Details (Tiers)" section. `cash_interest_rate_upper` and `cash_interest_valid_through` are retired, and `canary policy check` names them. | `flex_interest_tiers` |
| A buy whose conservative benefit over holding cash is zero or less is blocked (`cash_sweep_no_net_gain`). An unavailable estimate and `min_net_gain` stay advisory. | `rpc.CashSweepBlockerNoNetGain` |
| Among the listed bills inside the maturity window, the sweep buys the one with the highest conservative benefit. The ladder rung only breaks ties. If no bill is above zero, the currency holds. The owner set the EUR window to 28–120 days in the policy file. | `cashplan/bills.go` |
| The fee per face from the last accepted WhatIf (IBKR's check of an order's fee and margin, which places nothing) is kept per currency and instrument, across restarts. | daemon.db `cash_sweep_fee_rates` |

The compiled per-currency defaults are in `policyfiles.DefaultSweepCurrency`:
maturity 28–91 days (EUR to 182) and four rungs.

The sizing numbers have no compiled default. If one is missing, the sweep
holds at `needs_your_number`. `canary policy ensure` writes the values the
owner approved (`policyfiles.SweepWrittenDefaults`), backs the file up and raises
`policy_version`.

`min_tranche` is retired. It is still read, but never written.

## Reserve and sizing

### The reserve

- Reserve = max(`reserve_floor_base`, `reserve_pct_nlv` % of NLV, planned
  needs). It is held in the base currency first.
- `keep_cash` remains each currency's settlement float.
- If the base currency falls short, the shortfall is kept in the other
  currencies before they invest. It never makes them sell.
- If base cash is unknown, the other currencies' buys hold.
- If any percentage of NLV is set (the reserve's or the order size's) and NLV
  cannot be read, every currency holds, sales included.
- Among sweep rows, restoring liquidity comes before investing.
- Planned needs are 0 for now, with a stated reason: there is no record of
  an approved exercise or an announced withdrawal. `cashplan.PlannedNeeds` is
  the place where they would plug in.

### Order size

- A buy lies between `min_order_notional` and
  max(`max_order_notional`, `max_order_pct_nlv` % of NLV).
- A redemption sells the gap and is not held to the minimum. It is held to
  the same cap, and the next cycle sells the rest.

### Benefit estimate

The estimate starts from redemption at par. From that it takes away:

- the entry price, at max(limit, live ask),
- the reserved maximum fee,
- the cash interest given up, at the broker's credit rate.

Without a rate, the estimate is unavailable and blocks nothing.

### Borrowing

- A currency is borrowed when its balance is below −1 unit of its own money.
- With `no_buy_while_borrowed = true` (what `policy ensure` writes), a
  borrowed or unknown state holds every invest row (`currency_borrowed`,
  `borrowing_unknown`). The row stays listed, and blocked.
- Redemptions are never held.

### Settlement routes

- USD bills: SMART, T+1, on Federal Reserve payment days.
- EUR bills: SMART, T+2, on TARGET days; T+1 for trades from 11 October
  2027 (Regulation (EU) 2025/2075).
- The calendars cover 2026–2028. Outside that range the currency holds.
- GBP and CAD have no calendar or route, so they hold.

## Funding-weighted reserve (built, not commissioned)

This is an alternative reserve. It spreads one EUR cushion across the
currencies according to each one's verified funding need
(`internal/risk/cash_sweep_reserve.go`). Writing
`currency_priority` or `reserve_cushion_eur` opts into it.

No production code supplies `FundingEvidence`. So the opt-in reads
`reserve_calibration_required` and emits no proposals. A file without either
key keeps its behaviour and its fingerprint.

- Every currency's reserve must be funded from broker-settled cash before any
  opt-in buy.
- Cash elsewhere, a forecast sale or a bill's collateral value never
  clears a deficit.
- Future bill sales, the exercise of protective options, borrowing and FX
  conversions create no funding credit.
- A zero cushion is an explicit owner choice. It is never inferred.
- EUR valuation needs an account with EUR as its base currency. An account
  with another base holds.
- The funding observer and the frozen 1, 2 and 5 session studies are partial
  evidence (`internal/risk/cash_sweep_observer.go`;
  `go test ./internal/risk -run CashSweepFrozen`). They cannot create
  `FundingEvidence`, `NAVFloorPassed` or `MarginPassed`. The study numbers
  are experiments, not policy.
- Each changed planning decision is appended to daemon.db as
  `cash_sweep_decision`. It is a planning receipt, never a claim that an
  order was sent.
- If writing that audit record fails, every opt-in proposal holds.

### Open before commissioning

This implementation work remains:

- exact option deliverables and settlement deadlines,
- settled-share availability,
- dated rate, dividend and FX inputs,
- measured exit capacity,
- a bound on stressed margin (current margin, or one WhatIf, is not one),
- reconciling overlap with working orders.

Two questions are open:

- Can a documented, conservative margin model, checked against what the
  broker reports, stand in for a stress-margin number from the broker? A
  P/L report must not be relabelled as stress-margin evidence.
- Instead of blocking every study, may a missing source be bounded
  conservatively? That would mean no coverage credit for settled shares and
  no exercise credit for long options.

One owner decision is pending. It is asked only once the sources are wired:
whether to accept a concrete shock envelope and exit horizon, if the Rulebook
cannot supply them. Do not ask for a general permission to activate.

## Phase B

Phase B is the half of the sweep that talks to the broker: contract details
for bills and bonds, quotes, classifying held bills, choosing a bill and the
order path.

- The USD bill universe is TreasuryDirect's public bill list. It is read
  daily, kept in daemon.db (`cash_sweep_us_bill_universe_v1`), and served for
  up to 48 hours.
- For EUR, GBP and CAD, the universe is the owner's `isins` for each
  currency. `canary policy check` warns `sweep_nothing_to_buy` when a non-US
  bill currency lists none.
- A held bill counts as a cash equivalent when two things hold: its issuer is
  the issuer of an instrument in the currency's vocabulary (A6), and it has
  at most 397 days left.
- A holding that cannot be resolved makes the currency
  `equivalents_unclassified`.
- `canary market --symbol <ISIN|CUSIP> --type BILL|BOND [--json]` runs the
  same lookup the sweep uses. With `--json` it lists every request form and
  frame.

### Phase B order path

- An invest row's key includes the bill's contract id. A different bill, or a
  changed order, is a new row with a new notice and a full veto window.
- The preview re-reads the line by contract id, on its own session.
- It refuses a closed session before asking for any quote (`market_closed`).
- It prices the limit. A buy is at the mid rounded down, never below the
  bid. A sell is at the mid rounded up, never above the ask.
- It then runs one WhatIf. Every existing gate still decides.
- The unit check, for an invest preview: the WhatIf's change in initial
  margin, divided by the order's expected value, must lie in [0.005, 1.2].
  Outside that range the preview reads `bill_unit_mismatch`. It also blocks
  the instrument until a preview comes back clean. That block is held in
  daemon memory.
- A stale bill quote or mark blocks the row (`fresh_bill_quote_required`).
- The preview holds while an order for the same bill and side is working, or
  has been sent and not yet acknowledged.
- A pre-authorised row is due at the session open plus five minutes, after
  the full window.
- An automatic order never exceeds the quantity in its notice.

## Broker assumptions

Each of these is an assumption to verify, never a fact. The constants are in
`cashSweepInstrumentConventions` (`bondline/conventions.go`).

- A1: IBKR pays about benchmark − 0.5% above 10,000 per currency. For the
  estimate, the Flex tier rates replace this.
- A2: bill initial margin is about 1%, and ETF margin 25–50%.
- A3: German tax measures bill rolls in EUR. The FX component is taxable.
- A4: `$LEDGER` CashBalance is trade-date cash (this stands). `$LEDGER` also
  carries settled cash per currency (refuted; see F2).
- A5: each instrument has its own quantity unit and price convention. For
  `us_tbill`, `de_bubill` and `fr_btf`, one unit is 1,000 of face. For
  `uk_tbill` and `ca_tbill`, one unit is 1 of face (unproven). Prices are per
  100 of face.
- A6: a held bill's issuer is read from its identifier. US Treasury bills
  have CUSIP prefixes 912794–912797; otherwise the ISIN's country decides.
- A7: a bill is asked for with its identifier as the symbol. Bond prices
  arrive per 100 of face and yields in percent, with no generic ticks.
- A8: contract details carry minimum size, size increment, minimum tick and
  hours.
- A9: the WhatIf for a bill buy reports an initial-margin change of about
  0.01 of value in a margin account, and about 1.0 in a cash account.
- A10: US bills are secType `BILL`. Other bills are asked for as BILL, then
  as BOND, and the row records which one resolved.

## Broker findings

These are broker behaviours seen live. The code relies on them.

- F1 (2026-09-30): a US bill asked for by `secIdType` CUSIP returns IBKR code
  200. So the identifier is asked for as the symbol first.
- F2 (2026-09-30, 2026-10-02): `$LEDGER:ALL` carries no per-currency settled
  cash. The bare `SettledCash` tag is one figure for the whole account. TWS
  sends `SettledCashByDate` per currency on the full account-value stream,
  and that is the source. The BASE row is never a currency's settled cash.
- F3 (2026-09-30): a US bill asked for as BOND finds nothing. It is a BILL
  (A10).
- F4 (2026-09-30): IBKR may send a bond frame with only a few fields filled
  in. A frame counts as a line when its identity decodes. A missing maturity
  or currency is a named gap. The sweep still refuses a line without a
  maturity or size rules. Every frame that answers a bond request is logged
  and returned in `attempts`.
- F5: IBKR counts EUR bills in units of 1,000 EUR of face, like US bills.
  `de_bubill` and `fr_btf` use `face_1000`; the BTF follows the Bubill,
  unproven. EUR BOND lines named by identifier keep `face_1`, which this
  evidence does not reach.

## Not built or open

- `proof pending: first USD invest-row preview on a live session`. That
  preview should show a WhatIf verdict with a margin ratio near 0.01, the
  line's size rules equal to the draft's, and `cash_sweep.session.source`
  taken from the broker's hours.
- ETF fallback: there is no ETF resolution by contract id. A failed bill
  search keeps the cash and retries.
- A spread limit for bills: no policy number exists. Setting one needs an
  owner decision.
- A comparison of the margin rate with the bill yield. The borrowing rule is
  categorical by decision.
- Settlement routes and unit proof for GBP and CAD.
- A queue path for opening buys.
- Commissioning the funding reserve, above.
