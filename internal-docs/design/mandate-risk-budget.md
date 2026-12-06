# Mandate risk budget

The mandate keeps the book's measured loss inside the room left under the
owner's maximum loss. It refuses orders that add risk while the book is outside
that room or cannot be measured, and it cuts the book back on a breach. Read
this before changing `internal/mandate`, `internal/risk/mandate.go` or
`internal/daemon/mandate_*.go`.

State, checked against the code 2026-12-06 10:07 CET: built. Inactive until the
owner writes `[mandate]` into `risk-policy.toml`. The forced reduction places
nothing by itself until `mandate_reduction` is listed under
`[authority].pre_authorised`. `[mandate]` has no default. Beside a written
`[mandate]`, daemon start writes four sub-tables once, each on a dated owner
decision: `iv_fallback`, `index_hedge`, `regime_gate` and `reduction`
(`mandate_defaults_policy_file.go`). A table the owner deleted stays deleted.

## Decision

Owner decisions; each number lives in `risk-policy.toml` under the key named.

- 2026-10-14 06:26 to 06:52 CEST ("Protection that acts"). Maximum loss D = 30% (`[mandate]
  max_loss_pct`) of equity less a tax reserve (`tax_reserve_base`), counted from
  `started_at` against a cash-flow-adjusted high-water mark. Volatility target
  15% a year (`vol_target_pct`). On a breach, one reduce-only batch,
  pre-authorised with the 30-minute veto, released when risk is back inside, not
  when P&L recovers. "The system should run by itself within risk boundaries."
- 2026-10-14. Sleeve figures owner 7, core 6, overlay 4 (`[mandate.sleeves]`).
  Since 2026-10-18 `owner_vol_pct` is recorded and not read.
- 2026-10-14, D4. Broad index funds take `index_gap_shock_pct`, single names
  `gap_shock_pct`.
- 2026-10-14 about 16:10 CEST. At the maximum loss the book is reduced to its
  hedges ("Yes, flatten to hedges"); the veto still applies.
- 2026-10-17 06:47 CEST. A bill purchase passes the gate whatever the verdict
  (the drawdown brake too, 2026-11-17 16:08 CET). A bond stays refused: its rate
  risk is not measured. The exemption is not widened further.
- 2026-10-18 08:06 CEST. The machine gets its own risk allocation ("give the
  machine its own seat (replacing D1 and largest-contributor-first)").
- 2026-10-18 15:31 CEST. A sleeve inside its allocation keeps adding while
  another is over ("The gate").
- 2026-10-18 21:41 CEST. The owner sleeve's stop, delegated to the agent ("Need
  your judgement, be on the aggressive side").
- 2026-10-23 18:22 CEST. Option buys are gated by premium at risk; a human-only
  override lifts the additions gate.
- 2026-10-27 19:50 CET. The verdict compares the loss measure with the loss
  room; volatility stays as the sizing input.
- 2026-11-03 10:51, 11:21, 13:29 CET. The reduction cuts cheapest relief first
  and may give price on a cheap leg. The batch is sent nearest expiry first,
  options before shares, the cheaper relief first within one expiry, behind the
  expiry cuts.
- 2026-11-17 09:33 CET. An unfilled automatic cut steps toward the bid.

The mandate departs from risk-policy.md decision 3 ("No auto-increase") on
purpose: its budget follows the high-water mark. Declared risk capital, the
protected floor and the drawdown brake are untouched.

## Meaning

- **Risk base**: equity less `tax_reserve_base`.
- **Budget base**: the high-water mark of the cash-flow-adjusted risk base since
  `started_at`. A flow moves it one for one and creates neither a drawdown nor a
  false high. A new high counts once a second reading at least five minutes
  later confirms it, at the lower of the two. While the mandate is active the
  drawdown brake measures from the same mark.
- **Room**: `clamp(1 − drawdown_pct / D, 0, 1)`.
- **Loss room**: `max_loss_pct / 100 × budget_base × room`.
- **Volatility budget**: `vol_target_pct / 100 × budget_base × room`. It sizes
  the sleeve allocations and the machine strategies.
- **Gap cap per underlying**: `room × D / 100 × budget_base × gap_room_pct / 100`.
- **Measurement**: historical simulation over 252 daily returns with every leg
  revalued (`internal/mandate`). Bills, bonds and currency conversions are
  listed as not modelled. Any other unmodelled security type makes the verdict
  unknown.
- **Index gap group** (owner, 2026-10-30 09:41 and 09:58 CET): the lines on
  `mandate.BroadIndexInstruments`, the Micro S&P future among them, take one
  index gap together at the full gap, and the cap applies to their net loss.
- **Returns proxy**: the core's fund moves with SPY's local returns
  (`mandate.ReturnsProxies`), because it closes hours before the US. An order
  for it the book does not hold is priced at its limit, or refused without one.
- **Short history** (decided by the supervising agent, 2026-11-24 07:23 CET, not
  an owner instruction): a name held only long with fewer than 253 closes is not
  simulated; its whole value counts as lost in every scenario
  (`verdict.short_history`). A short line on such a name keeps the verdict
  unknown.

### Verdict and additions gate

- The verdict is `within`, `reduce` (over the loss room, or any gap breach) or
  `unknown` (anything the measurement lacks, each reason named). Nil is
  unavailable, never zero.
- Unknown, and stock and ETF additions refused, when: equity is missing or
  older than `capital.max_equity_age_minutes`; positions are not current; the
  account's base currency is unproven or differs from `capital.base_currency`;
  a series is missing or stale; an option lacks IV or spot; a rate is missing;
  the cached verdict is older than five minutes; a material `[mandate]` key is
  unwritten; a cash flow is suspected. Option buys: see "Options, the override
  and the exposure view".
- The mandate status clock (`mandate_status.go`) records when the verdict's
  status last changed, across restarts, so the verdict says how long it has
  read as it does.
- The gate is the `mandate_budget` blocker at the drawdown brake's four points:
  order preview, strategy preview, admission, the wire guard. A close, a reduce,
  a hedge-symbol put buy and a bill buy pass.
- While the verdict reads `within`, the gate re-evaluates the book with the
  order added and refuses one that would breach the room or create or deepen a
  gap breach. For `reduce`, see "The gate".
- A stock or ETF order on a name without a fresh series is refused and the
  series fetched (option buys: see "Options").
- Release is automatic at the next `within`. There is no latch.

## Forced reduction

The daemon proposes a reduce-only batch back inside the room
(`mandate_reduction.go`, bucket `mandate_reduction`). The bucket is absent from
the embedded default; unarmed, the rows wait for the owner's hand.

- **Trigger.** Two scheduled verdicts reading `reduce`, five to fifteen minutes
  apart. A read's own evaluation never counts. `unknown` sizes nothing.
- **Episode.** Opens with the first batch and lasts until `within`.
- **Target.** Loss measure at or under 0.95 × the loss room, every gap cap met
  (`mandateReductionTargetFactor`).
- **Order of cuts**, re-sized at every verdict: an in-the-money long option
  within three sessions of expiry whose exercise would push the book over; names
  over their gap cap; then cheapest relief first, the most loss measure removed
  per unit of market value given up. A held index hedge the book no longer needs
  is bought back in its own phase (`hedge`). Earlier orders (largest
  contributor, sleeve furthest over, largest premium per name) are superseded.
- **Never cut.** Short options are never bought back. Shares covering short
  options, and shares long options would deliver at exercise, are never sold.
  Hedge-listed puts and protection legs are never sold. Where the target needs
  them the status says a covered position needs the owner's hand.
- **Working orders.** A line a working stop or trail holds leaves the plan and
  is named under `left_out`.
- **Rows** are reduce-only DAY limits with `never_skip_veto`.
- **Price.** A pre-authorised cut gives half the way from the mid toward the bid
  within the spread cap, worst price 25% from its mark. An option cut beyond the
  spread cap goes at the bid when the give is at most `[mandate.reduction]
  cheap_leg_give_pct_of_loss` of the loss it removes.
- **Stepping** (`mandate_cut_step.go`). An unfilled cut the scheduler placed
  moves to the current bid after `unfilled_step_after_minutes`, at most
  `unfilled_steps` times, never below its worst price. A step is taken only
  while the breach's row for the line is served and not held, past the
  session's opening offset, on a live two-sided quote, and under the arming the
  order was placed under. Not stepped: an order the owner confirmed (owner,
  2026-10-22 15:26 CEST), a queued authorisation, a stop, a strategy order, an
  order another origin modified, a cut Desk's controller sent, anything while
  pre-authorised submission is paused.
- **Caps.** One order is held to the lower of
  `[buckets.risk_reduction].max_order_notional` and the `[order_limits]` cap,
  and to `max_option_contracts` unless the order gate passes it as a
  delta-reducing exit (owner, 2026-11-13 12:27 CET). A cap never takes an order
  below one unit.
- **Veto clock.** A re-sized row keeps its clock while it stays within one lot
  above the size the notice named; growing further starts a new notice and a
  full window. A row served again in its episode after it dropped out, was
  blocked or was refused as stale keeps its clock (owner, 2026-11-03 20:47
  CET); the clock pauses for the gap (review, 21:17 CET). A row the owner
  ignored, or that left because proposals were switched off, passes no clock
  on. A clock started before the session is renewed at the open. The owner's
  veto holds the line for the rest of the episode.
- **Quote.** The cut prices from a live bid and ask received after the request
  and is dated by them, never by the last trade (owner, 2026-11-03 20:47 CET).
- **Hold.** An unknown, stale or changed-book verdict holds standing rows
  (`mandate_sizing_held`).
- **Release.** `within` withdraws every standing row. Nothing is cancelled at
  the broker.
- **Submission.** Only the scheduler and `submitAutomatic`, origin
  `daemon-preauthorised`, every write gate unchanged, the full veto window even
  under a latched brake. Not queueable for the open; at a stress open the rows
  wait 30 minutes after the options open. Every retry revalidates. An unknown
  or possibly transmitted outcome stays fenced.
- **At the maximum loss** the room and every gap cap are zero; after the same
  two readings the batch reduces the book down to what it may not cut.

### Undeclared cash flows

An equity move that P&L and declared or statement flows do not explain, above
max(1% of equity, 1,000 in base currency), is a suspected flow
(`mandate_flow_suspected`). The high-water mark holds and the verdict is unknown.

- Not a suspicion: a re-mark with cash and quantities unchanged
  (`mandate_mark_move`), and a move the broker's executions carry
  (`mandate_trade_move`) when the fill poll covers the span.
- Still held: a deposit beside a trade, a transfer in kind, an assignment or
  expiry, a futures, bond or currency trade.
- It clears when declared or statement flows bring the unexplained part back
  under the threshold, when the broker's executions carry the whole cash and
  quantity change, or on a reconciled statement covering its New York date. A
  held reading that fits both a P&L reset and continuous P&L is cleared by a
  statement covering the latest such reading or by executions that carry the
  whole change; a declaration does not clear it. By hand: `canary policy capital-event deposit|withdrawal --amount …
  --effective-at …`.
- Owner, 2026-10-19 06:35 UTC: keep the net-equity admission filter; do not
  hold the room at every ambiguous daily reset. Holding every reading whose P&L
  figure jumped while equity stood still was declined on 2026-10-18 22:15 CEST;
  such a reading is journaled, never held. The mark-move rule was taken by
  the integrating session under the owner's standing instruction; the owner may
  reverse it.

## Risk allocations

Owner, 2026-10-18 08:06 CEST: the machine has its own allocation inside the
whole-book limits, sized by what it runs; the owner has the rest. This replaces
D1 (`core-sleeve.md` §7). Terms (owner, 2026-10-18 08:50 CEST): risk budget,
sleeve, risk allocation; never "seat" or "share".

### Sleeves

- **Owner**: hand trades and anything the owner's Rulebook rules open.
  **Core**: `core-sleeve.md`. **Overlay**: reserved for a lab strategy on index
  options; none runs. Buckets that only reduce are no sleeve.
- A sleeve's use is the sum of its legs' Euler contributions. Uses add up to the
  book's risk.
- A machine allocation is `stage_pct / 100 × target_pct / 100 × budget_base ×
  room`, reserved only while its register entry is live
  ([strategy-register.md](strategy-register.md), section 2). A flat live sleeve
  keeps it.
- The owner's allocation is the budget less the machine's. The constitution
  refuses machine allocations above `vol_target_pct`.
- A sleeve is over when its use, or its standalone risk, exceeds its allocation.

### The owner sleeve's allocation and stop

Delegated 2026-10-18 21:41 CEST ("be on the aggressive side"); the agent set 25%
with no haircut on the allocation; review when the scorecard holds 100 entry
weeks. Key: `[mandate.sleeves] owner_stop_pct`, optional, below `max_loss_pct`.

- The sleeve's measure is the book's adjusted equity less the machine sleeves'
  marked P&L (`mandate_sleeve_stop.go`).
- At the stop the sleeve's use is pinned and half of it becomes the target.
- It releases only `min(5, stop / 2)` points under the stop
  (`mandate.SleeveStopRelease`). Without the band an oscillation halved the
  sleeve again and again.
- While engaged or held the owner's sleeve is reduce-only. Machine sleeves are
  untouched. While the measure cannot be read the stop keeps its last state.

### Placement

Each position stays in the sleeve of whoever opened it, for its life.

- The core's contract is the core's, whoever bought it.
- Every other register entry trades one line. Its units are what its own rows
  filled (`strategy_placement.go`). While it is live a hand buy of its line
  through Canary is refused; to trade it by hand the owner suspends the entry.
- Everything else is the owner's.

Rules 1 to 5:

1. An opening fill places its units in the sleeve of the order's origin.
2. A sleeve's own closing fill takes that sleeve's units. A fill on the whole
   line takes every sleeve's in proportion. The owner's hand sale takes the
   owner's first.
3. A position that crosses zero starts over with the crossing fill's origin.
4. Placed units sum to the broker's position. Units beside an entry's own
   fills are the owner's; the line is split and the entry holds until they are
   sold. An unreadable journal leaves a live entry's line whole in its sleeve.
5. Placement is never edited: no tag and no re-placement. A position that must
   move does so by a recorded owner instruction.

The two gate gaps: a combination order passes unmeasured while the verdict reads
within, and a hedge-symbol put buy counts as a hedge whoever sends it. A machine
sleeve's order gets neither pass.

Placement is read afresh at every verdict and is never unknown in this build; a
designed "unknown placement" state is not built. Residual: a hand buy of an entry's line in TWS after a hand sale of
its units reads as the entry's.

### The gate

- While the verdict reads `within`, the book with the order must stay inside.
- While it reads `reduce`, a risk-adding order passes when its own sleeve is
  inside its allocation, by use and on its own risk, and stays there.
- Held for every sleeve's stock and ETF additions: an unknown or stale verdict,
  a new or deeper gap breach, no room at the maximum loss.
- A sleeve over its allocation adds nothing, even an order that would lower
  its use.
- A strategy row's buy is judged by the same function (`mandateVerdictHolds`).
- Open for the owner: the own-risk guard binds in every state, wider than the
  approval of 2026-10-18 17:24 CEST ("while over budget").

### The forced reduction

The allocations' cut order is superseded. The owner sleeve's stop still acts
through the same batch: with the stop engaged and the sleeve above its target,
the verdict is a breach reading; once the book is at its target only the owner's
sleeve is cut, in rows of phase `stop`; the episode stays open until release.

## Decision-grade history

The mandate keeps its own daily closes (`mandate_history.go`), apart from the
chart store: 320 closes, 253 needed, fresh within one completed US session. A
failed refresh keeps the last good series; no bar is invented.

## Options, the override and the exposure view

Owner, 2026-10-23 18:22 CEST.

1. An option buy is gated by premium at risk (`mandate_premium`): per name at
   most the Rulebook's `option_name_act_pct` of NLV, in total the regime set's
   premium budget. Without a limit, a rate or a current NLV it is refused.
2. For an option buy the whole additions judgement (an unknown verdict, the
   book with the order, the gap caps, the sleeve allocation, a name without
   history) rides on the preview as a warning, never a block. What still
   refuses it: the premium limits, no verdict or one older than five minutes,
   no room at the maximum loss, and the owner sleeve's stop. A short option
   opened to sell stays on the stock gate.
3. `canary policy override --control mandate.vol_target_pct --reason TEXT
   --hours N` lifts the additions gate for the owner's orders until it expires,
   the premium limits too (2026-10-29 14:28 CET). Human origin only; the one
   other path is Desk's console signed on the owner's device (`desk.override.*`,
   2026-10-29 15:31 CET: "one-click: yes, ok"), which is outside MCP and the
   CLI. Signed terms grant once, inside a ten-minute window; another control,
   a confirmation that relies on an earlier one, an unpinned device, other
   terms or another account grants nothing. A machine order never
   reads it. Still binding: the
   brake, the no-room hold, the owner sleeve's stop, order caps, device
   confirmation.
4. A put bought to protect shares held, its puts covering no more shares than
   the book holds long, is a hedge entry (owner, 2026-10-29 14:28 CET).
5. The mandate result's `exposure` shows the greeks and premium at risk per name. It is to
   watch, never to gate.

## The loss measure as the verdict's headline

- The loss measure is every bought option at today's value plus the loss to the
  stop of every stopped share line, plus the index hedge's loss
  (`IndexHedgeBase`). An unstopped share line counts nothing and
  is named `unstopped`.
- A hedge-listed long put is left out (owner, 2026-11-13 05:00 CET), except the
  contracts the book has outgrown ("Count the excess", 2026-11-14 06:49 CET).
  With no long book left every such put counts, and one the trim cannot measure
  makes the verdict unknown ("Count them, fail closed", 2026-11-14 09:45 CET).
- The reduction never sells those puts; the verdict reads `reduce` until the
  owner trims (rule 12's trim, owner's device only, 2026-11-14 05:45 CET).
- Protection premium is not counted in the premium budget, the per-name cap
  or the option buy gate since 2026-11-22 12:40 CET (commit `331bfba2`); it is
  shown beside the figure. From 2026-10-27 ("Count it") until then it counted.
  A put with no long book to protect, or past twice the widest band, is a
  directional short and counts.
- The expiry cut is still judged on volatility.

## Fallback volatility

Owner, 2026-10-28 08:51 CET. An option without a model volatility is priced at
the one its mark implies (`iv_source = "mark"`), accepted only under
`[mandate.iv_fallback]` (written at daemon start, owner 2026-10-29 07:06 CET).
The book is simulated at both edges of each leg's band
(`short_band_pct`, `month_band_pct`, `long_band_pct`). Within `measured_pct` of
the loss room the verdict stands; within `range_pct` only if it is the same at
both edges; beyond, unknown. Once the loss is over the room, or no room is
left, the width no longer decides: the verdict stands when it is the same at
both edges, else unknown (owner, 2026-11-07 07:33 and 08:03 CET).

- The band values rest on four sessions and three names. Re-measure them once
  the recorder has a few months.
- Not built: a last recorded volatility as a further fallback, a wider band
  around events, an option with no mark at all.

## Change control

- The owner revises `[mandate]` with a higher `policy_version`. Removing the
  table switches the mandate off and keeps the high-water mark.
- Apart from the override above, no exception admits an order the standing
  verdict refuses.
- `canary policy ensure` never writes the table. `canary mandate` is the daily
  view; `canary policy check` reports realised drawdown and volatility.

## Open and accepted

- Open for the owner: a veto of the row waiting behind a working cut does not
  stop that cut's steps.
- Open for the owner: the scope of the own-risk guard ("The gate").
- Accepted: one year of history at today's implied volatility, no rates or
  dividends.
- Accepted: covered positions are never reduced, so the book can stay over the
  room until the owner acts.
- Accepted: a flow netting against an opposite market move in one reading is
  unseen until the next statement; a lagging P&L feed can raise a false
  suspicion.
- Accepted: a change made to a working cut in TWS itself is not seen.
- Accepted: the core's allocation shrinks with the room between decisions while
  its holding does not.
