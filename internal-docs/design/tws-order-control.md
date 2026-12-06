# TWS order control

Canary can cancel or change an order the owner entered by hand in TWS. For
anyone touching `order.tws_cancel`, `order.tws_modify` or the client-0
session. Owner decision "TWS B", 2026-10-11 19:36 CEST; the code is in place
(`pkg/ibkr/tws_control.go`, `internal/daemon/tws_order_control.go`). The
paper proof is the owner's to run and the code cannot say whether it has
been.

## Contract

- TWS lets only client id 0 bind a hand-entered order. Canary opens a
  separate client-0 connection for one request: bind, find the order, act,
  wait for TWS's answer, disconnect. The main connection is untouched.
- The bind is `reqOpenOrders` as client 0, which binds the hand-entered open
  orders TWS lists, not only the target. Once bound, an order is an API order
  for the rest of the TWS session. This path never sends `reqAutoOpenOrders`:
  it would hand future hand orders over.
- Commands: `canary order tws-cancel PERM_ID` and `canary order tws-modify
  PERM_ID --quantity N --limit PRICE`. `canary orders open` shows which
  untracked rows the path can reach. No MCP tool or app route exists.
- Any working order with a permanent id can be cancelled. Only a DAY LMT
  stock or ETF order can be changed, to a whole quantity at most the reviewed
  one and above what has filled. A TRAIL or GTC hand order is cancelled and
  re-entered in TWS.

## The switch and the paper proof

- `trading.tws_order_control.enabled` is off by default and changes only
  from a human terminal ([platform-settings.md](platform-settings.md)).
- Paper works once the switch is on. The live account stays off until
  `trading.tws_order_control.paper_proven_at` exists, and needs a build with
  broker writes. Only the daemon writes it, after the first accepted paper
  request.
  Runbook: "Paper proof" in `docs/docs/operate/orders.md`.

## Gates

The request holds `brokerWriteMu` throughout. Every refusal leaves the order's
terms untouched; one after the bind (step 5 or TWS's own refusal,
`tws_broker_refused`) leaves it bound.

1. The ordinary broker-write gate. A cancel passes the freeze; a change does
   not.
2. The switch (`tws_order_control_off`).
3. The request journal: a repeat answers with its journaled outcome, or
   uncertain when none was recorded; another intent under the same id is
   refused (`tws_request_conflict`). A request without an id is journaled
   under a daemon-made one after step 4.
4. The broker's order inventory must show the order, untracked by Canary's
   journal, with the terms the owner reviewed (`tws_inventory_unavailable`,
   `tws_order_not_found`, `tws_order_not_eligible`, `tws_order_changed`).
5. At the bind the order is matched again by permanent id and every term and
   must still be working (`tws_order_not_working`). A busy client-0 slot, a
   failed connect or an unfinished bind refuses (`tws_client0_busy`,
   `tws_control_connect`, `tws_bind_incomplete`).

A request sent and unanswered is `tws_outcome_uncertain`: read `orders
open`. Nothing is retried.

## The journal

Request and outcome rows live in the core store's event log under
`tws-control:<account>:<mode>:…`, marked `bound_from_tws`. They are not
order-journal rows, so a bound client-0 id never advances Canary's own
order-id floor.
