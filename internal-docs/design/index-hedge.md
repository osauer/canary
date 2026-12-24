# Index hedge

The index hedge protects the book against a broad market fall. It is a short
position in the Micro E-mini S&P 500 future (MES), sized so that a 10% fall
in the S&P changes the book's value by about zero. The code is in
`internal/daemon/index_hedge_*.go`; this page also covers how the mandate
treats a future.

The simulator tier drives the hedge from plan to buy-back
(`twssim_index_hedge_trading_test.go`); no hedge has been sent live.

Placing a hedge needs two things: `[mandate.index_hedge] max_contracts` in
`risk-policy.toml`, and the futures permission at IBKR. A working cut is a
sale of a held long line that is already working at the broker. Proof
pending: the first live hedge sized beside a working cut.

## Decisions

- The instrument is MES, and the size is "to neutral": a 10% fall leaves
  the book about even.
- "Flatten" in Desk means to neutral by cuts. Closing everything stays a
  separate emergency action in Desk.
- A held hedge counts its loss in a 10% index rise in the loss measure
  (`index_hedge_base`). So it spends loss room like any other line. The loss
  measure is what the book stands to lose by the mandate's count, and the
  loss room is how much more loss the mandate allows
  ([glossary](../../docs/docs/understand/glossary.md)).
- When the policy file has a written `[mandate]`, daemon start writes
  `[mandate.index_hedge] max_contracts = 25` and `[mandate.iv_fallback]`
  into it once, with a higher `policy_version`
  (`mandate_defaults_policy_file.go`). A table the owner wrote is kept. A
  table deleted afterwards stays deleted.
- IBKR offers no way to read the futures permission. The daemon learns it
  from a WhatIf of one contract at each start and then daily. A WhatIf is
  IBKR's check of an order's commission and margin effect without placing
  it. The daemon refuses the hedge while IBKR shows the permission not
  enabled (`broker_permissions.go`).
- The index gap stress nets the hedge against the broad index lines
  (Placement, item 6).
- The sale follows its own rule at the maximum loss (see "At the maximum
  loss").

## The plan

The plan says how many contracts to sell and which one. It comes from
`canary proposals reduce --portfolio --mode hedge --plan`.

- **Size.** The hedge is sized on the mandate's index stress of the whole
  book. Locked hedges are included, and working sales are counted as sold.
  The count is the floor of the fall's loss divided by one contract's offset,
  so the book never ends up short of the index. The count is then lowered to
  the largest the sale's rule (below) admits. If not even one contract fits,
  the plan says `hedge_over_mandate_cap`. Nothing is sold when the fall
  already leaves the book even (`nothing_to_hedge`), or when the loss is
  under one contract's offset (`below_one_contract`).
- **Contract.** The front MES quarterly, taken from IBKR's contract details.
  A contract within 7 days of expiry is skipped.
- **Mandate model.** The future is a linear line under the key `MES FUT`. It
  moves with SPY's returns and is stressed by the index gap. The key is not
  the bare symbol because ES is also a listed company.

## Placement

1. A held MES is the same `MES FUT` leg the plan uses.
2. Without `[mandate.index_hedge] max_contracts` the hedge still prices, but
   placing it is refused (`index_hedge_unplaceable`). There is no
   `allow_future_short`.
3. A future reaches the broker in two shapes only. Both go through the one
   device-confirmed path (`index_hedge_order.go`):
   - **The hedge sale.** The daemon previews it from the plan. It is a limit
     at the bid, DAY, in US regular hours only (`outside_regular_hours`
     otherwise), with no stop. The position after the sale must stay within
     `max_contracts`, counting other months, pending sales and uncertain
     commitments. A sale over the cap is refused, never resized
     (`index_hedge_over_max`). A hedge within the cap is exempt from the
     order cap.
   - **Its close.** Either a percent reduce of the held line with
     `--include-hedges`, or the mandate reduction's own buy-back row (see "At
     the maximum loss"). The portfolio sweep never selects a hedge.

   Every other future order is refused.
4. Gate classification of the sale: see "At the maximum loss".
5. From ten days before a held contract's expiry, the plan carries
   `roll_due`. While the book without its hedges reads within the mandate, it
   carries `hedge_not_needed` (`docs/docs/operate/protection.md`).
6. The index gap nets the hedge. One index gap moves the future and every
   line on `mandate.BroadIndexInstruments` together, by the full
   `index_gap_shock_pct` (`gap_shock_pct` while that is not written), with no
   beta scaling. The gap cap applies to the group's net loss. An addition is
   refused only when it adds or deepens a breach (`mandateGapBreachAdded`).
   The hedge sale does not read the gap cap (see "At the maximum loss").
   Not modelled: the basis between SPY and the future, and a fund's tracking
   error.

## At the maximum loss

For the hedge sale, the rules below replace the loss-measure and gap tests.
This lets the hedge go on at zero loss room, when the book needs it most.
The measure itself is unchanged: a hedged book still counts the rise loss.

- **The sale** (`indexHedgeSaleRefusal`). The sale must lower the 10% fall's
  loss without taking it below zero. The 10% rise must not start to lose, or
  lose more than it did.
- **The close** (`mandateHedgeCloses`). The reduction buys back whatever has
  passed neutral. It does this with a `mandate_reduction` row of phase
  `hedge`, rank 0, with its own veto clock (the time in which the owner can
  stop it before Canary places it), priced at the ask. The row stays out of
  the relief ranking, where a future's small value would unwind the hedge
  before the first call sold. These are left as they are: a locked hedge
  (one on the owner's keep list), an ignored row, and a hedge with a
  buy-back or sale already working.
  Within the loss room, with no owner sleeve stop engaged, the batch
  withdraws and nothing buys the hedge back.
- **A hedge never makes the reduction sell.** Cuts are sized on the book
  without its short hedges.
- **A cut still working** (`hedgeBookWithWorkingSales`). The plan and
  placement measure the book as it will read once its working sales fill.
  These do not count: a stop or trail, a sale that would raise the fall, a
  sale opening a short, a buy, and a cut not yet sent. A working sale that
  cannot be read is left out of the size, and preview and placement refuse.
  A cut that lapses leaves the hedge short of neutral, never past it.
- **What still bounds it.** `max_contracts`, neutral sizing, the rise rule,
  a limit at the bid, and DAY in regular hours. Every sale also needs the
  WhatIf and the device. Every automatic close needs the standing authority
  and the veto.
- **Worst case.** The index rises and the names do not follow, which the
  model's betas do not show. The loss is then the short's face value times
  the rise. One contract loses about 3,300 EUR in a 10% rise at 2026-11-06
  prices, and 25 contracts about 83,000 EUR. If calls sell after the hedge
  was sized, the part past neutral stays short until the next verdict and one
  veto window. If that runs past the close, it stays short to the next open.
  Nothing protects it while the machine sleeps.

## Held by the owner

- Grant the futures permission at IBKR (Settings, Trading Permissions,
  Futures, United States, CME).
- Prove the path live: a WhatIf of the hedge sale on the live session, on
  the owner's instruction, before the first real hedge.
