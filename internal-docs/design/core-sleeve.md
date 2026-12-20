# Core sleeve

The core is the mandate's rule-based index sleeve. It holds one EUR-hedged
S&P 500 fund while a monthly trend filter is on, sized to the core's risk
allocation. It is a beta allocation the owner chose, with a drawdown filter. It
claims no alpha, and no Sharpe, IC or e-value tests it (S1 under "Design
review").

Phases 1 to 3 are built, Desk's half included (Desk `automatic_live.go`). Each
month Canary serves the core's decision as one proposal row, in bucket
`core_rebalance`. Either of two routes sends it:

- **Option A.** The owner confirms the row on a device.
- **Option B.** Desk's controller sends it under the standing mandate, the
  authority the owner signs on a device
  ([desk-execution.md](desk-execution.md), "Automatic authority"). Its two
  levels are Protection (protection and reductions) and Fully armed (risk-adding
  buys too). A buy needs Fully armed. A sale goes under Protection too.

The FX rule of section 4 is not built. The policy file says whether the core
runs live (`stage`, under "Policy keys").

The code is in `internal/core` and `internal/daemon/core_*.go`. The policy
schema is `[mandate.core]`.

## Design review

Each finding of the design review has a label, which code cites.

- **B1.** At its cap, the core would breach the one-name gap cap. Answer: D4
  (section 7), and a buy keeps the core's gap at most at 0.95 of its cap.
- **S1.** Honesty: the lab supplies the parity fixture and the kill rule only.
  Core fills score in sleeve `core`. They are reported, never gated.
- **S2.** The 10% band was picked on turnover alone. No return was looked at.
- **S3.** Whipsaw, tax on realised gains and hedge carry are unmeasured. The tax
  treatment is to be confirmed with the owner's tax adviser.
- **S4.** The typed buy exception, described below.
- **S5.** The fund closes hours before the US, so the mandate measures it on
  SPY's returns.
- **S6.** A sale to zero continues past the window. A hold stops buys and serves
  only the sale to zero that the frozen month wants, for the owner's review. A
  month that reads differently than frozen serves none.
- **S7.** The series is read on the line's primary exchange by contract id,
  never through SMART, IBKR's routing across venues.
- **S8.** The window skips US-closed sessions and London's early closes.

**Adopting an existing IBCF holding.** IBCF is the owner's name for the
core fund (`core.Symbol`). Every share of the core's contract is the core's, whoever
bought it. The rule sells any excess beyond the band. A second
line of the fund, held under another contract id, holds the core.

## 1. The rule

The rule's parameters are compiled with `core-ibcf-v1`. Changing one means a
new lab spec and a new rule. A `spec_hash` that is not the compiled rule's
holds.

### Instrument and series

- The policy names the fund and its currency (`[mandate.core] isin`,
  `currency`). IBKR's record names the line, the venue and the calendar
  (`core_resolve.go`).
- `core-ibcf-v1` is compiled for one fund in EUR. Another `isin` or `currency`,
  or an account base currency other than EUR, holds the core.
- The daemon holds when IBKR lists more than one line, or when the line differs
  from the one last used. The hold lasts until the owner writes `con_id`
  (`canary core resolve`).
- A written `con_id` that is not one of the ISIN's lines holds too. So does a
  written `exchange` that IBKR does not list the line on.
- The signal is the line's own closes, under key `core:con:<contract id>`,
  judged on its exchange's calendar. An exchange without an embedded calendar
  holds.
- There is no fallback series. A missing, stale or suspect series holds the
  month.

### Decision, trend and size

- The decision day is the month's last session on the line's calendar.
- The target is computed from half an hour after that close. It is frozen with a
  digest of its inputs, and a later reading that differs holds
  (`core_target_drift`).
- The trend is on when the decision close is above the mean of the last ten
  month-end closes.
- Target notional is `core_vol_pct` of budget base × room over σ, capped at
  `max_value_pct`, scaled by `scale_pct`, in whole shares. σ is the largest of
  two volatility estimates and a 15% floor.
- The served target is the lower of the frozen target and today's. The frozen
  target is a ceiling, never a floor.

### Rebalance and no-trade band

A row is served only when one of these is true:

- the trend is off and shares are held (the row sells all);
- no shares are held and the target is positive;
- the difference exceeds `band_pct` of the target.

The order must also be worth `min_order_base`. The sell-all always goes.

While an order for the contract is working or unconfirmed, the owner's
included, or while the order inventory cannot be read, the row is served
blocked, so nobody sends it.

### Window and order terms

- **Window.** The first five sessions after the decision on which both the
  line's exchange and the US trade (`core.WindowSessions`), with one order per
  session. What is left of a buy, or of a partial sale, when the window ends
  waits for the next decision. A sale to zero continues until sold.
- **Due time.** Fifteen minutes after the US cash open (`core_due.go`). Before
  then the row reads `opening_window` and is held (`core_before_due_time`).
- **Terms.** LMT DAY at the live mid, tick-snapped, never crossing the mid
  against the owner. No market order and no repricing. A buy whose limit is
  more than 10% from the decision close holds
  (`core_limit_far_from_decision_close`). A sale's limit is not checked.
- **Price guard** (`core.Guard`). A daily move beyond ±8% needs SPY's
  corroboration, or the month holds. A volatility estimate outside 5% to 100%
  holds too.
- **No owner queue.** A queue to the open would cap the row at the last close.
- **Adaptive is not used** (D2). Adaptive is an IBKR order algorithm.
  Whether IBKR accepts it for the line is unverified.

## 2. Where it lives

Canary computes the rule, the target, the quantity and the limit
(`internal/core`, `core.target`), and it builds the row. The owner (A) or
Desk's controller (B) decides to send it. Desk and Torok never supply a size or
a price.

`core_rebalance` is never pre-authorisable. Pre-authorising it would arm
risk-adding buys with a policy line instead of the device-confirmed mandate.

### The one typed exception

Core buys need a typed exception to `authority.close_reduce_only`
(`coreOpenException`, review S4). It sits beside the cash sweep's exception and
currency leveling's. It is bound to the row it was sized for:

- the row's contract;
- a regular-session LMT DAY BUY in the row's currency;
- that row's quantity, never more than the target less the holding.

It is checked at preview, at prepare and at submit. A `strategy_rebalance` buy
takes the same exception on its own line. Every other buy under
`close_reduce_only` is still refused. Core sales are ordinary reductions.

### Phase 2 as built

Phase 2 is option A: the owner confirms each row on a device.

- A row is served only while the register resolves the core live, its contract
  is resolved, the month is decided and the window stands. The daemon sends
  nothing by itself.
- A buy is served blocked while a `mandate_reduction` row of the line stands
  (`core_buy_beside_reduction`).
- A row served while the entry holds carries `core.owner_review`. The standing
  mandate never sends it (blocker `owner_review`), and it never stands in for a
  forced reduction of the line.
- Not built: the cash sweep's planned need from a pending core buy; the
  contract-details check at preview.

### Phase 3 as built

Phase 3 is option B: when the owner arms the system, the strategies are live.
Desk sends through `desk.execution.submit` with authority `automatic`
(`desk_execution_submit.go`). That call:

- verifies the standing mandate against the daemon's own record. A saved AUTO
  bit, a policy line or `stage = "live"` arms nothing.
- classifies the row itself. A strategy row's buy is the only `add`, and it
  needs scope `full`. Under Protection the buy is refused after journaling. The
  row's sale is a `reduce` under Protection.
- journals the request under the row's session episode before anything reaches
  the broker. So one decision yields at most one request a session.
- refuses, before journaling, a strategy row that is not ready now (its
  exchange closed, before the due time, a stale quote). The session's episode
  stays free.
- journals a hard refusal (the row withdrawn, a stale revision), which uses the
  episode.
- sends through the one order path, with origin `desk-automatic`. The wire
  guard re-reads the mandate.

By item number:

| Item | State |
|---|---|
| 13: one admission for funds across manual, automatic and pre-authorised work | not built |
| 16 to 18: Desk's adapters, controller and device arming | built in Desk |
| 19: Adaptive | stays at D2's plain limit |
| 20: recovery witnesses with a simulated daemon | not proven |

## 3. The mandate

- A core buy is judged in the core's sleeve (`mandate-risk-budget.md`, "The
  gate"). An unknown verdict admits none. A book over budget admits a core buy
  while the core stays inside its own allocation. Core sales always pass the
  mandate gate.
- **Headroom** (`strategyHeadroomFits`). A buy is the largest quantity that:
  - leaves the book at most at 0.95 of the budget;
  - creates or deepens no gap breach;
  - keeps the core's gap at most at 0.95 of its cap;
  - keeps the core inside its allocation.

  So a core buy by itself never sets up a forced sale. The budget bound does
  not apply while the book is already over budget.
- **Kill rule.** A live core without a written `kill_drawdown_k` holds
  (`strategy-evaluator.md` §3). Only the spec's drawdown test is measured.
  The owner judges its Sharpe and cost tests; Canary does not measure them.
- **Forced reduction.** A reduction sale and a core sale of the line merge into
  one row. A core sale served for the owner's review does not merge. No core
  buy is sent while a reduction row of the line stands. The design's "no
  buy-back in the month of a forced cut" has no rule of its own in the row
  builder: once the reduction row is gone, a buy is sized again under the
  headroom.
- **Controls.** The brake, Freeze, MANUAL and Disarm stop core buys and cancel
  nothing. An Auto lock on the fund stops core sales too. Under option B, a
  brake engagement holds a full mandate at Protection until the owner confirms
  full again on a device ([desk-execution.md](desk-execution.md), "Automatic
  authority").
- **Protection (D5).** The core's contract is outside the daemon's
  pre-authorised protection sales (`automaticBucket`). The forced reduction
  still covers it. `desk.execution.submit` carries no such check for a
  protection or reduction row that Desk's controller sends on the line.

## 4. The FX rule

Not built. No code reads it. The proposed rule would keep USD exposure under
20% of NAV:

- Over 20% of net liquidation on two daily readings, with free USD cash: one
  conversion row toward a proposed 15% target, for the owner to confirm. Option
  B would never send a conversion. New USD bill buys would hold while exposure
  is over the cap.
- Over 20% from USD securities alone: reported only (D3).
- The proposed home is `[cash.currency_cap]`. The target and the two-reading
  debounce are proposals the owner has not written.

## 5. Safety invariants

1. Only Canary computes the target, the quantity and the limit.
2. One frozen target per month. A partial fill never makes a new one.
3. At most one core order per session.
4. A core buy is funded from settled EUR, without a loan or a conversion. The
   check is the stock Add admission, which runs only while the policy writes
   `[position_add] admission_contract`.
5. The core never sells more than it holds.
6. `core_rebalance` reaches the broker only through the owner's device or the
   standing mandate's wire fence. The fence needs Fully armed for a buy, and
   Protection or Fully armed for a sale.
7. Missing, stale or suspect data holds. No series is substituted.

## 6. Open

- The lab's design run that writes the kill rule's reference is blocked until
  the lab harness carries EUR instruments and the band.
- Unverified: that IBKR's daily bar equals the exchange's closing auction
  price.
- Unverified: that the fund settles T+2, and that a bill redemption settles
  inside the window.
- `min_order_base` rests on Xetra rates. Calibrate it from fills.
- The embedded calendars end in 2028. Past that, the core holds.

## 7. Owner decisions

- **D1**: whole book only. Replaced by the risk allocations
  (`mandate-risk-budget.md`, "Risk allocations").
- **D2**: for the core only, a plain DAY limit at the mid. Every other automatic
  order keeps the "no fallback" rule.
- **D3**: report now, futures hedge later. Never a USD loan.
- **D4**: 12% for broad index funds, as `[mandate] index_gap_shock_pct` over
  `mandate.BroadIndexInstruments`. A line not on that list keeps
  `gap_shock_pct`. Adding a line is a reviewed change.
- **D5**: the core fund stays out of protection's automatic sales.
- No shadow or witness run is a step the core must pass.

## Policy keys

`[mandate.core]` (`risk.ConstitutionMandateCore`) takes these keys:

- `rule`, `isin`, `currency`, `scale_pct`, `band_pct`, `min_order_base`,
  `max_value_pct`;
- optional: `con_id`, `exchange`, `spec_hash`, `stage`, `kill_drawdown_k`.

No default acts. A missing key holds the core and names it. So does an
unwritten `[mandate.sleeves] core_vol_pct` or `[mandate] index_gap_shock_pct`.
An unwritten `stage` reads shadow. `stage = "live"` also needs `spec_hash` and
`kill_drawdown_k`. Once `stage` is written, `scale_pct` is 25, 50 or 100.
