# Protective stop exemption and guard

How a protective stop passes the order gates, how two Canary sales of one
position are kept from selling it twice, and how Canary keeps its own stops no
larger than the position. For anyone changing `internal/daemon/protective_*.go`
or the order risk gate. State 2026-12-06 09:56 CET: built and released
(Canary 5ca14221).

## Owner decisions

- 2026-10-05 17:36 CEST, "exempt with the guard": a broker-side stop sized to
  a long stock position passes the notional cap, and a guard keeps Canary's
  stops within the position. The cap lives in the risk constitution's
  `[order_limits]` (2026-10-05 19:56 CEST). The delta-reducing exit exemption
  of 2026-10-07 08:13 CEST ([risk-policy.md](risk-policy.md)) stands beside
  this one; an order passes the cap when either applies.
- 2026-10-12 19:55 CEST: "if my confirmed (through API) position size is 70,
  one must be able to sell 70. [...] If someone sells at the same time through
  TWS, that's unfortunate and should be restricted outside of Desk." A sale of
  at most the confirmed long position of its exact contract is admitted, for
  any instrument and order type, whatever else is working and whether or not
  the open-order inventory can be read. Only an order that opens or flips a
  short needs `allow_stock_short` or `allow_option_sell_to_open`. This
  replaced the narrower admission of 2026-10-10 07:28 CEST ("Admit them").
- 2026-10-12 20:53 CEST: two orders Canary placed or admitted must never
  double-sell. A hand order in TWS is the owner's.
- 2026-10-20 08:00 CEST: the socket an order was placed through is not part of
  its identity. An open order with the current account, mode and client id is
  changed through TWS or IB Gateway alike.

## What the gates refuse

- "Confirmed" is the current, complete, account-scoped portfolio projection.
  A stale or incomplete one refuses the sale in plain words.
- The cap exemption (`protective_exit.go`) covers a single stock or ETF `SELL`
  of type `TRAIL`, `TRAIL LIMIT`, `STP` or `STP LMT` that closes or reduces a
  long position, when the complete current all-client open-order inventory of
  the same account and mode shows the contract's other working sells plus
  this one within the position. Hand orders count. Unavailable, stale,
  incomplete or foreign-scope inventory never exempts. A modify that only
  lowers the quantity of a working sell stop is exempt without the inventory condition.
- It skips the notional cap only; every other rule still decides. Admission
  reads the inventory again, so a hand sale entered after the preview
  withdraws it. A proposal it cannot cover carries
  `protective_exit_competing_sell`, `protective_exit_inventory_unavailable` or
  `protective_exit_exceeds_position`.

## One-cancels-all

Also cited as "One-cancels-all beside Canary's own stop".

- Every sell stop or trail Canary places is sent in its own IBKR group,
  `canary-oca-<order ref>`, type 2: when one member fills, even in part, the
  broker reduces the others and routes one at a time. Canary relies on one
  property only: no member can sell what another member sold. Wire fields,
  from IBKR's `Order.proto`: `ocaGroup = 27`, `ocaType = 30`.
- Membership is decided at admission and journaled. It is never on the signed
  draft and never taken from a request. The broker's open-order echo is the
  authoritative report.
- A later Canary sale that, with Canary's own stop, would sell more than is
  held joins the stop's group by name.
- A working order's group cannot be changed, and Canary sends no request it
  cannot verify. A stop without a type-2 group is therefore shrunk to what the
  sale leaves, or cancelled, each change awaited for 3 seconds, before the
  sale is sent. If the change is refused, uncertain, unconfirmed or the stop
  filled meanwhile, the sale is refused. An unlinked sale is never sent beside
  Canary's own stop.
- A stop Canary did not place is never linked or changed.

## Guard

- On the proposal cadence the guard compares each working sell stop or trail
  the journal tracks as Canary-placed with the position less Canary's own
  working sales outside the stop's group. Nothing left: cancel. Less than the
  stop: shrink through a replacement preview and the ordinary modify path,
  every other term kept.
- A pass needs a concrete broker scope, a current complete portfolio
  projection, the complete open-order inventory and the journal; otherwise it
  pauses. A step acts only when planned on consecutive passes at least 20 s
  apart and still planned under the broker write lock.
- Writes carry the origin `daemon-protective-guard`, accepted only under a
  grant naming the exact order and change (cancel, or shrink to exactly the
  planned quantity). Every other write gate still decides. A freeze blocks a
  shrink and allows a cancel.
- A stop Canary did not place is reported, never touched. The owner's notice
  is the existing Protection reconciliation episode.
- A change to an order this process did not place needs the broker's report
  on the current socket naming the row's permanent id, account and reference;
  until then it is refused. A callback pairs with a journal row only on exact
  broker evidence in the same account, mode and client id. Client 0 never
  adopts an order.

## Residual risk accepted

- While the daemon is down, and for the 30 to 60 s between a hand sale and the
  guard's second pass, a triggered stop can sell shares no longer held. A hand
  sale in TWS beside a Canary stop or sale can sell the line twice (owner,
  2026-10-12 19:55 CEST).
- A stop placed before groups existed is shrunk before its first Canary sale
  is sent, which lowers protection while that sale works. A sale whose stop
  change is unconfirmed is refused while the stop stays smaller.
- After a linked partial fill the broker's "proportionate" reduction may
  leave the stop smaller than the position: less protection, never more sold.
