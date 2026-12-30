# TWS order control

Canary can cancel or change an order the owner entered by hand in TWS
(Trader Workstation, IBKR's desktop trading application). TWS only lets the
special API client with id 0 take control of such an order, so Canary opens
a short client-0 session for each request. The RPC methods are
`order.tws_cancel` and `order.tws_modify`; the code is in
`pkg/ibkr/tws_control.go` and `internal/daemon/tws_order_control.go`.

## Contract

- TWS lets only client id 0 bind a hand-entered order. To bind is to take an
  order under API control.
- Canary opens a separate client-0 connection for one request. It binds,
  finds the order, acts, waits for TWS's answer and disconnects. The main
  connection is untouched.
- The bind is `reqOpenOrders` sent as client 0. It binds every hand-entered
  open order TWS lists, not only the target.
- Once bound, an order stays an API order for the rest of the TWS session.
- This path never sends `reqAutoOpenOrders`, because that would hand future
  hand orders over too.
- The commands are `canary order tws-cancel PERM_ID` and
  `canary order tws-modify PERM_ID --quantity N --limit PRICE`.
  `canary orders open` shows which untracked rows (orders Canary's journal
  does not track) the path can reach.
- No MCP tool or app route exists.
- Any working order with a permanent id can be cancelled.
- Only a DAY LMT (limit, for the day) stock or ETF order can be changed.
  The new quantity must be a whole number, at most the reviewed quantity
  and above what has filled.
- A TRAIL (trailing stop) or GTC (good-till-cancelled) hand order is
  cancelled and re-entered in TWS.

## The switch and the paper proof

- `trading.tws_order_control.enabled` is off by default. It changes only
  from a human terminal ([platform-settings.md](platform-settings.md)).
- Paper works once the switch is on.
- The live account stays off until `trading.tws_order_control.paper_proven_at`
  exists. Live also needs a build with broker writes.
- Only the daemon writes `paper_proven_at`, after the first accepted paper
  request.

The runbook is "Orders placed in TWS" in `docs/operate/orders.md`.

## Gates

A request holds `brokerWriteMu` from start to finish. It passes these steps
in order. Every refusal leaves the order's terms untouched. A refusal after
the bind (at step 5, or TWS's own refusal, `tws_broker_refused`) leaves the
order bound.

1. The ordinary broker-write gate. A cancel passes the freeze; a change does
   not.
2. The switch (`tws_order_control_off`).
3. The request journal. A repeated request answers with its journaled
   outcome, or with uncertain when none was recorded. A different intent
   under the same id is refused (`tws_request_conflict`). A request without
   an id is journaled under one the daemon makes, after step 4.
4. The broker's order inventory must show the order, untracked by Canary's
   journal, with the terms the owner reviewed (`tws_inventory_unavailable`,
   `tws_order_not_found`, `tws_order_not_eligible`, `tws_order_changed`).
   A change that raises the value left to fill must also pass what an order
   of that size placed through Canary passes: `[order_limits]`, the drawdown
   brake, the mandate and the broker's class permissions
   (`order_risk_limit`). Unreadable positions, currency or limits refuse it.
   The same evidence is read again right before the send. A change that
   leaves that value the same or lower adds no risk and skips these checks.
5. At the bind, the order is matched again by permanent id and every term,
   and it must still be working (`tws_order_not_working`). A busy client-0
   slot, a failed connect or an unfinished bind refuses
   (`tws_client0_busy`, `tws_control_connect`, `tws_bind_incomplete`).

A request that was sent but got no answer is `tws_outcome_uncertain`; read
`orders open` to see what happened. Nothing is retried.

## The journal

Request and outcome rows live in the core store's event log under
`tws-control:<account>:<mode>:…`, marked `bound_from_tws`. They are not
order-journal rows. So a bound client-0 id never advances Canary's own
order-id floor.

The outcome is recorded even when the request has ended: its deadline passed,
or the daemon stops. A request that ends before TWS has answered is recorded
as uncertain, one that ends before the send as refused. The refusal says how
far the request came. Before the bind it reads "The request ended before
anything was sent to TWS." From the bind on it reads "The request ended before
the cancel or change was sent.", because the bind may have reached TWS and
bound the order. An outcome is missing only when the daemon dies, or its store
cannot be written, between the send and the record. No later run fills it in:
the request id reads uncertain for good, and `orders open` says what became of
the order.
