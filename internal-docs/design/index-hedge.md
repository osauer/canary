# Index hedge

The index hedge is a short position in the Micro E-mini S&P 500 future (MES),
sized so that a 10% S&P fall changes the book by about zero. Read this before
changing `internal/daemon/index_hedge_*.go` or how the mandate treats a future.

State, checked against the code 2026-12-06 10:07 CET: built. Placing a hedge
needs `[mandate.index_hedge] max_contracts` in `risk-policy.toml` and the
futures permission at IBKR. Proof pending: the first live hedge sized beside a
working cut.

## Decisions

- Owner, 2026-10-28 13:17 CET: the instrument is MES; the size is "to neutral".
  "Flatten" in Desk means to neutral by cuts. Closing everything stays a
  separate emergency action in Desk.
- Owner, 2026-10-28 20:07 CET: a held hedge counts its loss in a 10% index rise
  in the loss measure (`index_hedge_base`), so it spends loss room like any
  line.
- Owner, 2026-10-29 07:06 CET: daemon start writes `[mandate.index_hedge]
  max_contracts = 25` and `[mandate.iv_fallback]` once beside a written
  `[mandate]`, with a higher `policy_version`
  (`mandate_defaults_policy_file.go`). A table the owner wrote is kept; one
  deleted afterwards stays deleted.
- Owner, 2026-10-29 07:14 CET: IBKR offers no read of the futures permission, so
  the daemon learns it from a WhatIf of one contract at each start and then
  daily, and refuses the hedge while IBKR shows it not enabled
  (`broker_permissions.go`).
- Owner, 2026-10-30 09:41 and 09:58 CET: the index gap nets the hedge (item 6).
- Owner, 2026-11-06 14:23 CET: the sale rule at the maximum loss ("At the
  maximum loss").

## The plan

`canary proposals reduce --portfolio --mode hedge --plan`.

- **Size.** The hedge is sized on the mandate's index stress of the whole book,
  locked hedges included, with working sales counted as sold. The count is the
  floor of the fall's loss over one contract's offset, so the book never ends
  short of the index, lowered to the largest count the sale's rule below
  admits (`hedge_over_mandate_cap` when not even one contract fits). Nothing is
  sold when the fall already leaves the book even (`nothing_to_hedge`) or the
  loss is under one contract's offset (`below_one_contract`).
- **Contract.** The front MES quarterly from IBKR's contract details. A contract
  within 7 days of expiry is skipped.
- **Mandate model.** The future is a linear line under the key `MES FUT`, moved
  by SPY's returns and stressed by the index gap. The key is not the bare
  symbol, because ES is also a listed company.

## Placement

1. A held MES is the same `MES FUT` leg the plan uses.
2. Without `[mandate.index_hedge] max_contracts` the hedge still prices and
   placing it is refused (`index_hedge_unplaceable`). There is no
   `allow_future_short`.
3. A future reaches the broker in two shapes only, both through the one
   device-confirmed path (`index_hedge_order.go`):
   - the hedge sale, previewed by the daemon from the plan: a limit at the bid,
     DAY, US regular hours only (`outside_regular_hours` otherwise), no stop.
     The position after the sale, counting
     other months, pending sales and uncertain commitments, must stay within
     `max_contracts`; over it the sale is refused, never resized
     (`index_hedge_over_max`). A hedge within the cap is exempt from the order
     cap.
   - its close: a percent reduce of the held line with `--include-hedges`, or
     the mandate reduction's own buy-back row ("At the maximum loss"). The
     portfolio sweep never selects a hedge.

   Every other future order is refused.
4. Gate classification of the sale: replaced by "At the maximum loss".
5. The plan carries `roll_due` from ten days before a held contract's expiry and
   `hedge_not_needed` while the book without its hedges reads within the
   mandate (`docs/docs/operate/protection.md`).
6. The index gap nets the hedge. One index gap moves every line on
   `mandate.BroadIndexInstruments` and the future together by the full
   `index_gap_shock_pct` (`gap_shock_pct` while it is not written), with no
   beta scaling. The gap cap applies to the group's net loss. An addition is
   refused only when it adds or deepens a breach (`mandateGapBreachAdded`); the
   hedge sale no longer reads the gap cap ("At the maximum loss").
   Not modelled: the basis between SPY and the future, and a fund's tracking
   error.

## At the maximum loss

At zero loss room every hedge sale used to be refused, so the hedge could not
be put on when the book needed it most. The rules below replace the loss-measure and gap tests for
the sale. The measure itself is unchanged: a hedged book still counts the rise
loss.

- **The sale** (`indexHedgeSaleRefusal`). The 10% fall's loss is lower and not
  below zero, and the 10% rise does not start to lose or lose more than it did.
- **The close** (`mandateHedgeCloses`). The reduction buys back what has passed
  neutral: a `mandate_reduction` row of phase `hedge`, rank 0, with its own veto
  clock, priced at the ask. It stays out of the relief ranking, where a future's
  small value would unwind the hedge before the first call sold. A locked
  hedge, an ignored row and a hedge with a buy-back or sale already working are
  left as they are. Within the loss room, with no owner sleeve stop engaged,
  the batch withdraws and nothing buys the hedge back.
- **A hedge never makes the reduction sell.** Cuts are sized on the book without
  its short hedges.
- **A cut still working** (`hedgeBookWithWorkingSales`). The plan and placement
  measure the book as it reads once its working sales fill. A stop or trail does
  not count, nor a sale that would raise the fall, a sale opening a short, a buy
  or a cut not yet sent. A working sale that cannot be read is left out of the
  size, and preview and placement refuse. A cut that lapses leaves the hedge
  short of neutral, never past it.
- **What still bounds it.** `max_contracts`, neutral sizing, the rise rule, a
  limit at the bid, DAY in regular hours, the WhatIf and the device for every
  sale, and the standing authority and veto for every automatic close.
- **Worst case.** The index rises and the names do not follow, which the model's
  betas do not show: the loss is the short's face value times the rise. One
  contract loses about 3,300 EUR in a 10% rise at 2026-11-06 prices, and 25
  about 83,000 EUR. As calls
  sell after the hedge was sized, the part past neutral stays short until the
  next verdict and one veto window, or to the next open if that runs past the
  close. Nothing protects it while the machine sleeps.

## Held by the owner

- Grant the futures permission at IBKR (Settings, Trading Permissions, Futures,
  United States, CME).
- Prove the path live: a WhatIf of the hedge sale on the live session, on the
  owner's instruction, before the first real hedge. Not verified here whether
  this has been done.
