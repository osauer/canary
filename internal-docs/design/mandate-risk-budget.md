# Mandate risk budget

The mandate sets how much the book may lose. It measures the book's possible
loss against the room left under the owner's maximum loss. While the book
is outside that room, or cannot be measured, the mandate refuses
orders that add risk; on a breach it cuts the book back.

The mandate is inactive until the owner writes a `[mandate]` table into
`risk-policy.toml`. That table has no default. Once `[mandate]` is written,
daemon start writes four sub-tables beside it, once: `iv_fallback`,
`index_hedge`, `regime_gate` and `reduction`
(`policyfiles/mandate_defaults.go`). A table the owner deleted stays deleted.

The forced reduction places nothing by itself until `mandate_reduction` is
listed under `[authority].pre_authorised`.

The code is in `internal/mandate`, `internal/risk/mandate.go` and
`internal/daemon/mandate_*.go`.

## Decision

Each number lives in `risk-policy.toml` under the key named.

- **Maximum loss.** The maximum loss, D, is 30% (`[mandate] max_loss_pct`) of
  equity less a tax reserve (`tax_reserve_base`). It is counted from
  `started_at` against a high-water mark adjusted for cash flows.
- **Volatility target.** 15% a year (`vol_target_pct`).
- **Breach.** A breach brings one reduce-only batch. It is pre-authorised
  with the 30-minute veto: the owner is alerted and can stop each row within
  30 minutes before it is sent
  ([Protection](../../docs/operate/protection.md#pre-authorised-buckets)).
  Release comes when risk is back inside, not when P&L recovers.
- **Sleeves.** The book is split into sleeves (see "Sleeves"). Their
  volatility figures are owner 7%, core 6% and overlay 4%
  (`[mandate.sleeves]`). `owner_vol_pct` is recorded and not read.
- **Index gap shock (D4 in [core-sleeve.md](core-sleeve.md), section 7).** In
  the gap scenario, broad index funds take `index_gap_shock_pct`; single
  names take `gap_shock_pct`.
- **At the maximum loss** the book is reduced to what the reduction may not
  cut: its hedges and protection legs, the options sold short, the shares
  that cover them and the shares held options would deliver at exercise (see
  "Never cut" under "Forced reduction"). Those need the owner's hand. The
  veto still applies.
- **Bills and bonds.** A bill purchase passes the gate whatever the verdict,
  and passes the drawdown brake too. A bond stays refused, because its rate
  risk is not measured. The exemption is not widened further.
- **Risk allocations.** The machine gets its own risk allocation. The
  machine means the rule-based strategies of the
  [strategy register](strategy-register.md), the core first. This replaces
  D1 (whole book only) and the largest-contributor-first cut. A sleeve inside
  its allocation keeps adding while another sleeve is over (see "The gate").
- **The owner sleeve's stop** is delegated by the owner to an agent (see
  "The owner sleeve's allocation and stop").
- **Options.** Option buys are gated by premium at risk. A human-only override
  lifts the additions gate.
- **Verdict.** The verdict compares the loss measure with the loss room.
  Volatility stays as the sizing input.
- **Cut order.** The reduction cuts the cheapest relief first: the most loss
  removed per unit of value given up. It may accept a worse price on a cheap
  leg. The expiry cuts (step 1 of "Order of cuts") lead the batch. The rest
  are sent nearest expiry first, options before shares, and the cheaper
  relief first within one expiry.
- **Stepping.** An unfilled automatic cut steps toward the bid.

The mandate departs on purpose from decision 3 of
[risk-policy.md](risk-policy.md) ("No auto-increase"): its budget follows the
high-water mark. Declared risk capital, the protected floor and the drawdown
brake are untouched.

## Meaning

- **Risk base**: equity less `tax_reserve_base`.
- **Budget base**: the high-water mark of the cash-flow-adjusted risk base
  since `started_at`. A flow moves it one for one, and creates neither a
  drawdown nor a false high. A new high counts once a second reading, at least
  five minutes later, confirms it; it then counts at the lower of the two.
  While the mandate is active, the drawdown brake measures from the same mark.
- **Room**: how much of the maximum loss is still unused, from 1 (no
  drawdown) to 0 (at the maximum loss): `clamp(1 − drawdown_pct / D, 0, 1)`.
- **Loss room**: `max_loss_pct / 100 × budget_base × room`.
- **Volatility budget**: `vol_target_pct / 100 × budget_base × room`. It sizes
  the sleeve allocations and the machine strategies.
- **Gap cap per underlying**: `room × D / 100 × budget_base × gap_room_pct / 100`.
- **Measurement**: historical simulation over 252 daily returns, with every leg
  revalued (`internal/mandate`). Bills, bonds and currency conversions are
  listed as not modelled. Any other security type that is not modelled makes
  the verdict unknown.
- **Index gap group**: the lines on `mandate.BroadIndexInstruments`, the Micro
  S&P future among them. They take one index gap together, at the full gap,
  and the cap applies to their net loss.
- **Returns proxy**: the core's fund closes hours before the US, so it moves
  with SPY's local returns (`mandate.ReturnsProxies`). An order for it that the
  book does not hold is priced at its limit, or refused without one.
- **Short history**: a name held only long with fewer than 253 closes is not
  simulated. Its whole value counts as lost in every scenario
  (`verdict.short_history`). A short line on such a name keeps the verdict
  unknown. This rule is not an owner decision; an agent set it.

### Verdict and additions gate

The verdict reads one of three values:

- `within`;
- `reduce`: over the loss room, or any gap breach;
- `unknown`: the measurement lacks something. Each reason is named.

Nil means unavailable, never zero.

The verdict reads unknown, and stock and ETF additions are refused, when:

- equity is missing or older than `capital.max_equity_age_minutes`;
- positions are not current;
- the account's base currency is unproven or differs from
  `capital.base_currency`;
- a series is missing or stale;
- an option lacks IV or spot;
- a rate is missing;
- the cached verdict is older than five minutes;
- a material `[mandate]` key is unwritten;
- a cash flow is suspected.

Option buys follow their own rules: see "Options, the override and the
exposure view".

The mandate status clock (`mandate_status.go`) records when the verdict's
status last changed, across restarts. The verdict can then say how long it has
read as it does.

The gate is the `mandate_budget` blocker. It checks at the same four points
as the drawdown brake: order preview, strategy preview, admission and the
wire guard. A close, a reduce, a hedge-symbol put buy and a bill buy pass it.

- While the verdict reads `within`, the gate re-evaluates the book with the
  order added. It refuses an order that would breach the room, or create or
  deepen a gap breach.
- For `reduce`, see "The gate".
- A stock or ETF order on a name without a fresh series is refused, and the
  series is fetched. For option buys, see "Options".
- Release is automatic at the next `within`. There is no latch: nothing
  keeps the gate shut once the verdict reads `within` again.

## Forced reduction

On a breach the daemon proposes a reduce-only batch that brings the book back
inside the room (`mandate_reduction.go`, bucket `mandate_reduction`). The
bucket is absent from the embedded default. While it is unarmed, the rows wait
for the owner's hand.

- **Trigger.** Two scheduled verdicts reading `reduce`, five to fifteen minutes
  apart. A verdict a read computes for itself (the mandate read, a
  strategy target read, a reduce plan) never counts toward the two. An `unknown` verdict sizes nothing.
- **Episode.** An episode opens with the first batch and lasts until `within`.
- **Target.** The loss measure at or under 0.95 × the loss room, with every
  gap cap met (`mandateReductionTargetFactor`).
- **Order of cuts.** The batch is re-sized at every verdict and cuts in this
  order:
  1. an in-the-money long option within three sessions of expiry whose
     exercise would push the book over;
  2. names over their gap cap;
  3. then the cheapest relief first: the most loss measure removed per unit of
     market value given up.

  A held index hedge the book no longer needs is bought back in its own phase
  (`hedge`).
- **Never cut.**
  - Short options are never bought back.
  - Shares covering short options are never sold. Nor are shares that long
    options would deliver at exercise.
  - Hedge-listed puts and protection legs are never sold.

  Where the target needs them, the status says a covered position needs the
  owner's hand.
- **Working orders.** A line that a working stop or trail holds leaves the
  plan, and is named under `left_out`.
- **Rows.** Each row is a reduce-only DAY limit with `never_skip_veto`.
- **Price.** A pre-authorised cut gives half the way from the mid toward the
  bid, within the spread cap. Its worst price is 25% from its mark. An option
  cut beyond the spread cap goes at the bid when the price given up is at most
  `[mandate.reduction] cheap_leg_give_pct_of_loss` of the loss it removes.
- **Stepping** (`mandate_cut_step.go`). A cut the scheduler placed that has
  not filled moves to the current bid after `unfilled_step_after_minutes`. It
  steps at most `unfilled_steps` times, and never below its worst price. Those
  bounds are recorded before the order is sent and hold across a restart. A cut
  without them keeps its limit. A step is taken only when all of these hold:
  - the breach's row for the line is served and not held;
  - the session is past its opening offset;
  - there is a live two-sided quote;
  - the order is still under the arming it was placed under.

  These are not stepped: an order the owner confirmed, a queued authorisation,
  a stop, a strategy order, an order another origin modified, a cut Desk's
  controller sent, and anything while pre-authorised submission is paused.
- **Caps.** One order is held to the lower of
  `[buckets.risk_reduction].max_order_notional` and the `[order_limits]` cap.
  It is also held to `max_option_contracts`, unless the order gate passes it as
  a delta-reducing exit. A cap never takes an order below one unit.
- **Veto clock.**
  - A re-sized row keeps its clock while it stays within one lot above the
    size the notice named. Growing further starts a new notice and a full
    window.
  - A row served again in its episode keeps its clock after it dropped out,
    was blocked, or was refused as stale. The clock pauses for the gap.
  - A row the owner ignored, or one that left because proposals were switched
    off, passes no clock on.
  - A clock started before the session is renewed at the open.
  - The owner's veto holds the line for the rest of the episode.
- **Quote.** A cut prices from a live bid and ask received after the request,
  and is dated by them, never by the last trade.
- **Hold.** An unknown, stale or changed-book verdict holds the standing rows
  (`mandate_sizing_held`).
- **Release.** `within` withdraws every standing row. Nothing is cancelled at
  the broker.
- **Submission.**
  - Only the scheduler and `submitAutomatic` submit, with origin
    `daemon-preauthorised`. Every write gate applies unchanged.
  - The full veto window runs, even under a latched brake.
  - Rows cannot be queued for the open. At a stress open they wait 30 minutes
    after the options open.
  - Every retry revalidates.
  - An order whose outcome is unknown, or that may have been transmitted,
    stays fenced: it is never retried.
  - A cut proven not sent when the daemon stopped is sent once more after the
    restart, with bounds worked out for the fresh row
    ([protection.md](../../docs/operate/protection.md#after-a-restart)).
- **At the maximum loss** the room and every gap cap are zero. After the same
  two readings, the batch reduces the book down to what it may not cut.

### Undeclared cash flows

An equity move that P&L and declared or statement flows do not explain is a
suspected flow (`mandate_flow_suspected`) when it is above max(1% of equity,
1,000 in base currency). The high-water mark then holds and the verdict is
unknown.

These are not a suspicion:

- a re-mark with cash and quantities unchanged (`mandate_mark_move`);
- a move the broker's executions carry (`mandate_trade_move`), when the fill
  poll covers the span.

These are still held: a deposit beside a trade, a transfer in kind, an
assignment or expiry, and a futures, bond or currency trade.

A suspicion clears when:

- declared or statement flows bring the unexplained part back under the
  threshold;
- the broker's executions carry the whole cash and quantity change; or
- a reconciled statement covers its New York date.

A held reading may fit both a P&L reset and continuous P&L. It is cleared by a
statement covering the latest such reading, or by executions that carry the
whole change. A declaration does not clear it.

To declare a flow by hand: `canary policy capital-event deposit|withdrawal --amount …
  --effective-at …`.

The net-equity admission filter still applies. The room is not held at
every ambiguous daily reset. A reading whose P&L figure jumped while equity
stood still is journaled, never held. The mark-move rule was set under the
owner's standing instruction, and the owner may reverse it.

## Risk allocations

The machine has its own risk allocation inside the whole-book limits, sized by
what it runs. The owner has the rest. This replaces D1 (`core-sleeve.md` §7).
The terms are risk budget, sleeve and risk allocation; never "seat" or
"share".

### Sleeves

The book is divided into sleeves:

- **Owner**: hand trades, and anything the owner's Rulebook rules open.
- **Core**: see `core-sleeve.md`.
- **Overlay**: reserved for a lab strategy on index options. None runs.

Buckets that only reduce are not a sleeve.

- A sleeve's use is the sum of its legs' Euler contributions (each leg's
  share of the book's measured risk). The uses add up to the book's risk.
- A machine allocation is `stage_pct / 100 × target_pct / 100 × budget_base ×
  room`. It is reserved only while its register entry is live
  ([strategy-register.md](strategy-register.md), section 2). A live sleeve
  that is flat keeps it.
- The owner's allocation is the budget less the machine's. The risk
  constitution (`risk-policy.toml`) refuses machine allocations above
  `vol_target_pct`.
- A sleeve is over when its use, or its standalone risk, exceeds its
  allocation.

### The owner sleeve's allocation and stop

The owner delegated this stop to an agent, which set it at 25%, with no
haircut on the allocation. It is reviewed when the
[scorecard](decision-scorecard.md) holds 100 entry weeks. The key is
`[mandate.sleeves] owner_stop_pct`; it is optional, and lies below
`max_loss_pct`.

- The sleeve's measure is the book's adjusted equity less the machine sleeves'
  marked P&L (`mandate_sleeve_stop.go`).
- At the stop, the sleeve's use is pinned and half of it becomes the target.
- The stop releases only `min(5, stop / 2)` points under the stop
  (`mandate.SleeveStopRelease`). Without this band, a measure moving back
  and forth across the stop would halve the sleeve again and again.
- While the stop is engaged or held, the owner's sleeve is reduce-only.
  Machine sleeves are untouched.
- While the measure cannot be read, the stop keeps its last state.

### Placement

Placement decides which sleeve a position belongs to. Each position stays in
the sleeve of whoever opened it, for its life.

- The core's contract is the core's, whoever bought it.
- Every other register entry trades one line. Its units are what its own rows
  filled (`strategy_placement.go`). While the entry is live, a hand buy of its
  line through Canary is refused. To trade the line by hand, the owner suspends
  the entry.
- Everything else is the owner's.

Placement follows five rules:

1. An opening fill places its units in the sleeve of the order's origin.
2. A sleeve's own closing fill takes that sleeve's units. A fill on the whole
   line takes every sleeve's units in proportion. The owner's hand sale takes
   the owner's units first.
3. A position that crosses zero starts over with the crossing fill's origin.
4. Placed units sum to the broker's position. Units beside an entry's own
   fills are the owner's: the line is split, and the entry holds until they are
   sold. An unreadable journal leaves a live entry's line whole in its sleeve.
5. Placement is never edited: no tag and no re-placement. A position that must
   move does so by a recorded owner instruction.

The gate has two gaps:

- a combination order passes unmeasured while the verdict reads `within`;
- a hedge-symbol put buy counts as a hedge, whoever sends it.

A machine sleeve's order gets neither pass.

Placement is read afresh at every verdict, and is never unknown in this build.
A designed "unknown placement" state is not built. One residual case remains: a
hand buy of an entry's line in TWS, after a hand sale of its units, reads as
the entry's.

### The gate

- While the verdict reads `within`, the book with the order must stay inside.
- While it reads `reduce`, a risk-adding order passes when its own sleeve is
  inside its allocation, by use and on its own risk, and stays there.
- Stock and ETF additions are held for every sleeve on an unknown or stale
  verdict, a new or deeper gap breach, or no room at the maximum loss.
- A sleeve over its allocation adds nothing, even an order that would lower
  its use.
- A strategy row's buy is judged by the same function
  (`mandateVerdictHolds`).
- The own-risk guard (a sleeve's standalone risk against its allocation)
  applies in every state. The owner approved it only for the time while over
  budget, so this is wider. It is open for the owner (see "Open and
  accepted").

### The forced reduction

The allocations' earlier cut order is superseded. The owner sleeve's stop
acts through the same batch:

- With the stop engaged and the sleeve above its target, the verdict is a
  breach reading.
- Once the book is at its target, only the owner's sleeve is cut, in rows of
  phase `stop`.
- The episode stays open until release.

## Decision-grade history

The mandate keeps its own daily closes (`internal/daemon/closeseries`), apart from the
chart store. It holds 320 closes and needs 253, fresh within one completed US
session. A failed refresh keeps the last good series. No bar is invented.

## Options, the override and the exposure view

1. **Premium at risk.** An option buy is gated by premium at risk
   (`mandate_premium`). Per name it is at most the
   [Rulebook](trading-rulebook.md)'s `option_name_act_pct` of NLV (net
   liquidation value); in total, the regime set's premium budget.
   Without a limit, a rate or a current NLV, the buy is refused.
2. **The rest is a warning.** For an option buy, the whole additions judgement
   is shown on the preview as a warning, never a block. That judgement covers an
   unknown verdict, the book with the order, the gap caps, the sleeve
   allocation and a name without history. What still refuses an option buy:
   - the premium limits;
   - no verdict, or one older than five minutes;
   - no room at the maximum loss;
   - the owner sleeve's stop.

   A short option opened to sell stays on the stock gate.
3. **The override.** `canary policy override --control mandate.vol_target_pct --reason TEXT
   --hours N` lifts the additions gate for the owner's orders until it
   expires, the premium limits too.
   - It is for human origin only. The one other path is Desk's console, signed
     on the owner's device (`desk.override.*`), which is outside MCP and the
     CLI.
   - Signed terms grant once, inside a ten-minute window. These grant nothing:
     another control, a confirmation that relies on an earlier one, an
     unpinned device, other terms, or another account.
   - A machine order never reads the override.
   - Still binding under it: the brake, the no-room hold, the owner sleeve's
     stop, order caps and device confirmation.
4. **Protective puts.** A put bought to protect shares held is a hedge entry,
   as long as its puts cover no more shares than the book holds long.
5. **Exposure.** The mandate result's `exposure` shows the greeks and premium
   at risk per name. It is for watching, never for gating.

## The loss measure as the verdict's headline

The loss measure is the sum of:

- every bought option at today's value;
- the loss to the stop of every stopped share line;
- the index hedge's loss (`IndexHedgeBase`).

An unstopped share line counts nothing, and is named `unstopped`.

- A hedge-listed long put is left out, except for the contracts the book has
  outgrown. With no long book left, every such put counts. One the trim cannot
  measure makes the verdict unknown (fail closed).
- The reduction never sells those puts. The verdict reads `reduce` until the
  owner trims ([rule 12's trim](trading-rulebook.md#the-20-rules), on the
  owner's device only).
- Protection premium is not counted in the premium budget, the per-name cap or
  the option buy gate. It is shown beside the figure. A put with no long book
  to protect, or past twice the widest band, is a directional short and
  counts.
- The expiry cut is still judged on volatility.

## Fallback volatility

An option without a model volatility is priced at the volatility its mark
implies (`iv_source = "mark"`). This is accepted only under
`[mandate.iv_fallback]`, which daemon start writes.

The book is then simulated at both edges of each leg's band
(`short_band_pct`, `month_band_pct`, `long_band_pct`), and the verdict is
decided like this:

- Within `measured_pct` of the loss room, the verdict stands.
- Within `range_pct`, it stands only if it is the same at both edges.
- Beyond that, it is unknown.
- Once the loss is over the room, or no room is left, the width no longer
  decides. The verdict stands when it is the same at both edges; otherwise it
  is unknown.

The band values rest on four sessions and three names. Re-measure them once
the recorder has a few months.

Not built: a last recorded volatility as a further fallback, a wider band
around events, and an option with no mark at all.

## Change control

- The owner revises `[mandate]` with a higher `policy_version`.
- Removing the table switches the mandate off and keeps the high-water mark.
- Apart from the override above, no exception admits an order the standing
  verdict refuses.
- `canary policy ensure` never writes the table.
- `canary mandate` is the daily view. `canary policy check` reports realised
  drawdown and volatility.

## Open and accepted

Open for the owner:

- A veto of the row waiting behind a working cut does not stop that cut's
  steps.
- The scope of the own-risk guard (see "The gate").

Accepted:

- One year of history at today's implied volatility, with no rates or
  dividends.
- Covered positions are never reduced, so the book can stay over the room
  until the owner acts.
- A flow netting against an opposite market move in one reading is unseen
  until the next statement. A lagging P&L feed can raise a false suspicion.
- A change made to a working cut in TWS itself is not seen.
- The core's allocation shrinks with the room between decisions, while its
  holding does not.
