# Protective stop exemption and guard

A protective stop is a sell stop on a long position. This page covers four
things: how such a stop passes the order gates, how Canary keeps two of its own
sales of one position from selling it twice, how it keeps its own stops no
larger than the position, and which stops may be good-till-cancelled (GTC).

The code is in `internal/daemon/protective_*.go`. The page also covers how a
protective stop meets the order risk gate, and the time in force of a
protective trailing stop.

## Owner decisions

- A broker-side stop sized to a long stock position passes the notional cap
  (the per-order limit on an order's value). The cap lives in the risk
  constitution's `[order_limits]` ([risk-policy.md](risk-policy.md), "Order
  limits").
- A guard keeps Canary's stops within the position.
- The delta-reducing exit exemption ([risk-policy.md](risk-policy.md)) stands
  beside this stop exemption. An order passes the cap when either applies.
- A sale of at most the confirmed long position of its exact contract is
  admitted. This holds for any instrument and order type, whatever else is
  working, and whether or not the open-order inventory can be read.
- Only an order that opens or flips a short needs `allow_stock_short` or
  `allow_option_sell_to_open`.
- Two orders Canary placed or admitted must never sell the same position
  twice.
- An order entered by hand in TWS (Trader Workstation, IBKR's desktop
  trading application) belongs to the owner.
- The socket an order was placed through is not part of its identity. An open
  order with the current account, mode and client id can be changed through
  TWS or IB Gateway alike.

## What the gates refuse

"Confirmed" means the current, complete portfolio projection for this account.
If that projection is stale or incomplete, the sale is refused with a plain
explanation.

The exemption from the notional cap is in `protective_exit.go`. It covers one
stock or ETF `SELL` that closes or reduces a long position. The order type must
be `TRAIL`, `TRAIL LIMIT`, `STP` or `STP LMT`.

- Canary reads the open-order inventory for the same account and mode, across
  all clients. It must be complete and current. The contract's other working
  sells plus this one must fit within the position. Hand orders count.
- An inventory that is unavailable, stale, incomplete or from another scope
  never grants the exemption.
- A modify that only lowers the quantity of a working sell stop is exempt
  without the inventory check.
- The exemption skips the notional cap only. Every other rule still decides.
- Admission reads the inventory again. A hand sale entered after the preview
  therefore withdraws the exemption.
- A proposal the exemption cannot cover carries
  `protective_exit_competing_sell`, `protective_exit_inventory_unavailable` or
  `protective_exit_exceeds_position`.
- A stop that buys back a held short has the same rule: while other working buy
  orders, from any client and of any type, already cover part of the short so
  that both could buy back more than is short, it carries
  `protective_exit_competing_buy`. Refresh reads the broker's orders at most 45
  seconds old; preview and submit read them afresh. When they cannot be read the
  stop waits (`protective_exit_inventory_unavailable`).

## One-cancels-all

Also cited as "One-cancels-all beside Canary's own stop".

IBKR can tie orders into a one-cancels-all (OCA) group.

- Every sell stop or trail Canary places goes out in its own IBKR group,
  `canary-oca-<order ref>`, of type 2. With type 2, when one member fills, even
  in part, the broker reduces the others and routes one at a time.
- Canary relies on one property only: no member can sell what another member
  sold.
- The wire fields, from IBKR's `Order.proto`, are `ocaGroup = 27` and
  `ocaType = 30`.
- Group membership is decided at admission and journaled. It is never on the
  signed draft and never taken from a request. The broker's open-order echo is
  the authoritative report of it.
- A later Canary sale that, together with Canary's own stop, would sell more
  than is held joins the stop's group by name.

A stop placed without a type-2 group needs different handling. A working
order's group cannot be changed, and Canary sends no request it cannot verify.

- Before the sale is sent, the stop is shrunk to what the sale leaves, or
  cancelled. Each change is awaited for 3 seconds.
- The sale is refused if the change is refused, uncertain or unconfirmed, or if
  the stop filled in the meantime.
- An unlinked sale is never sent beside Canary's own stop.
- A stop Canary did not place is never linked or changed.

## Putting a stop back

A stop shrunk or cancelled for a sale comes back when that sale fails. The code
is in `protective_oca_trading.go` and `orderbook/stop_restore.go`.

- Before the first stop is changed, what each stop was is stored in the
  `stop_restores` state document. A sale whose stops cannot be recorded is
  refused.
- Failed means provably unsent, by the journal's proof and with no
  contradiction from the broker's open orders and executions of the day, or
  refused by the broker, also after a partial fill. A cancelled or expired sale
  is not a failed one: the gap is reported only.
- Absence from the broker's lists proves nothing about a sale that may have
  left. Such a record is held and reported until the day of the sale ends,
  since the broker's executions cover the current day alone.
- A record is settled under the broker write lock: when the sale's request
  fails, after a broker refusal, on the proposal cadence and after a restart. A
  basket settles once no leg has another turn.
- The quantity is at most the stop's, and at most the position less every other
  working sell. A trail starts at the highest price on record for it, rounded
  up to the price grid.
- A new stop is refused, and the record ends, when its level is at or above the
  bid or the last trade: it would sell on arrival. The price is read before the
  review and again right before the send. Without a live or frozen bid that is
  not stale the record waits. A shrunk stop that grows still works at the
  broker and needs no such check.
- The write carries the guard's origin under a grant for one preview token, or
  for one order at one quantity. It never joins or changes another stop.
- The attempt is stored as used before its first byte. A refusal before that
  leaves it unused: a passing one (the freeze, evidence that moved) waits,
  another ends the record.
- A lock against automatic orders on the name holds the stop back. The keep
  list does not.
- The guard and the restore do not fight: the guard shrinks for the position
  and for Canary's working sales, and the restore counts the same position and
  the same sales.
- The fixed stop attached to a protected Add is reported only. The wire
  accepts it only as a child of its entry, and a change may only shrink it.
- An older binary ignores the document. It puts nothing back, and a newer one
  that starts later reports the record as past its day.

## Guard

The guard keeps each of Canary's stops no larger than what is left to protect.
It runs on the proposal cadence.

- It looks at each working sell stop or trail that the journal tracks as
  placed by Canary. It compares the stop with the position, less Canary's own
  working sales outside the stop's group.
- If nothing is left, it cancels the stop.
- If less is left than the stop covers, it shrinks the stop. The shrink goes
  through a replacement preview and the ordinary modify path, with every other
  term kept.

A pass needs a concrete broker scope, a current and complete portfolio
projection, the complete open-order inventory and the journal. Without all of
them the guard pauses. A step acts only when it was planned on consecutive
passes at least 20 s apart and is still planned under the broker write lock.

- The guard's writes carry the origin `daemon-protective-guard`. They are
  accepted only under a grant that names the exact order and change: a cancel,
  a shrink to exactly the planned quantity, or the return of a stop above.
- Every other write gate still decides.
- A freeze blocks a shrink and a stop's return, and allows a cancel.
- A stop Canary did not place is reported, never touched. The owner hears of it
  through the existing Protection reconciliation episode.
- A change to an order this process did not place needs the broker's report,
  on the current socket, naming the row's permanent id, account and reference.
  Until that report arrives the change is refused.
- A callback pairs with a journal row only on exact broker evidence in the same
  account, mode and client id.
- Client 0 ([tws-order-control.md](tws-order-control.md)) never adopts an
  order.

## Residual risk accepted

- While the daemon is down, a triggered stop can sell shares no longer held.
  The same is true for the 30 to 60 s between a hand sale and the guard's
  second pass.
- A hand sale in TWS beside a Canary stop or sale can sell the line twice.
- A stop placed before groups existed is shrunk before its first Canary sale is
  sent. That lowers protection while the sale works. If the stop change is
  unconfirmed, the sale is refused, and the stop is reported until the broker
  says what became of it.
- A stop that is away while the price passes its level is not put back.
- After a linked partial fill, the broker's "proportionate" reduction may leave
  the stop smaller than the position. That means less protection, never more
  sold.

## Trailing stop time in force

Which orders may be good-till-cancelled and who decides.

A DAY stop dies at each session close and misses the overnight gap. The
protection policy owns the choice, in
`[buckets.trailing_stop] tif`: `"DAY"` (the default) or `"GTC"`. GTC is the
owner's explicit decision.

- Any other value fails policy validation, even with the bucket disabled, and
  blocks proposals. Nothing maps an unknown value to DAY.
- Preview and the wire validator accept GTC only for `TRAIL`, `TRAIL LIMIT` and
  the stop child of a protected Add ([position-add.md](position-add.md)).
- A modify keeps the open order's value.
- Broker WhatIf (IBKR's check that reports an order's commission and margin
  effect without placing it) has the final word.
- The option profit trail is DAY only (`[buckets.trailing_stop.options] tif`).
  Time decay therefore cannot leave a premium trail working across sessions.
- A preview whose value differs from the proposal's is refused (`tif_drift`).
- A GTC row is never closed by the calendar. Only two things close it: the
  broker's error 135 on a write, or the open-order reconcile finding it absent
  from a complete snapshot (`closed_reconciled`). In the second case, whether it
  was cancelled or filled stays unknown locally.

Accepted risks:

- IBKR cancels GTC orders on corporate actions. The reconcile catches this
  within one sweep.
- A DAY option trail can still trigger from decay within the same session.
- A standing stop blocks a second protective proposal for the same contract and
  side, whatever its quantity (`existing_protective_order`).

Downgrade: an older binary rejects the key and blocks proposals, so remove the
key first. A GTC order already placed keeps working at the broker.
