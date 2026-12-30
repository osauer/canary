# Desk execution contract

Desk is the owner's separate console; it drives Canary over RPC. Its
controller, the deterministic part of Desk that selects which rules to act on,
sends orders through Canary. This page is the contract between them: the
requests Desk sends and the receipts Canary returns, the standing mandate that
authorises automatic orders, and the prepared proposal handoff Desk uses for a
single reviewed order.

The methods are `desk.execution.*` and `desk.authority.*`, and the types are
in `internal/rpc/desk_execution.go`. The page also covers arming (the
standing authority, see "Automatic authority"), the wire fence (the last
check before an order reaches the broker, see "The fence"), prepare, submit,
the readiness object and the decision log.

## One machinery, two authorisations

- **Automatic (served: the daemon answers it).** A `submit` with `automatic`
  carries the mandate's terms ID, the controller's private capability, its
  generation and the preferences hash ("Automatic authority" below). No
  addition may be listed before a protection or a reduction.
- **Manual batch (not served).** A `submit` with `batch` is refused, and
  `prepare_batch` is no method: only its types stand in `pkg/canaryrpc`, with
  nothing behind them. The agreed design is one device confirmation of exact
  terms, then the orders sent: reductions, then protection, then additions.
- A daemon that does not report a method or authority in `capabilities` is
  unavailable for it. There is no fallback to another write path.

## What submit refuses

- `authority_changed`: the mandate does not match Canary's own record of it
  (terms, capability hash, generation, preferences, running, armed scope,
  account). This is checked before journaling. The wire guard reads the
  mandate again under the wire lock before the first byte.
- `class_mismatch`: Canary classifies each row itself. An addition needs
  scope `full`. An entry-rule addition (`intent.add`) is not built
  (`intent_not_served`).
- `owner_review`: the row goes to the owner and is never sent under the
  mandate. It is refused before journaling, so nothing is spent, and again at
  the wire. A sale of a put on a hedge-listed index is refused with
  `protection_owner_only`.
- `owner_review` also covers a sale rule 1 (issuer concentration) proposes: a
  person confirms it. The check fails closed. Any sale in the
  `risk_reduction` bucket that is not rule 12's sale of index protection is
  refused, also when the row names no issuer and Canary cannot tell which
  rule proposed it. A sale of another bucket still goes, even when it covers
  rule 1's smaller trim of the same contract. A person's own send is not
  affected.
- Every item still passes policy, the hard drawdown brake, funding and
  margin. Desk may also branch on `drawdown_brake`, `episode_consumed`,
  `request_conflict`, `prior_outcome_unknown` and `proposal_changed`.

## Identity, journal and outcomes

- `request_id` is the idempotency key. The same ID with the same intent
  returns the original receipt. Another intent under that ID is refused.
- `episode_id` is the consumption key: an episode yields at most one order. A
  journaled request consumes its episode whatever the outcome, so a refused
  row is never retried under a new request ID.
- Every item is journaled before anything can reach the broker
  (`desk_execution.go`). Each ends in one of three outcomes:
  - `accepted`;
  - `refused`: nothing was sent;
  - `unknown`: it may have been sent, and only a lookup resolves it.
- The outcome is recorded even when the request has ended: its deadline
  passed, or the daemon stops. A request row without an outcome reads
  `unknown`, and no later run fills it in.
- A lookup answers `absent` only from a readable journal with no row for the
  request.
- After an `unknown` item, later additions are not sent. Protection and
  reductions still are.

## Reductions

- A limit or Adaptive reduction of a held long is admitted when it sells at
  most the position the broker's projection confirms, whatever else is
  working on the contract ([risk-policy.md](risk-policy.md), "Delta-reducing
  exits", held-long exits).
- **Reduce handoff (served).** `trade_proposals.reduce_preview` and
  `reduce_portfolio_preview` return a preview token (a daemon-signed record of
  one order preview) per order, with exact terms and a `price_bound`. The
  submits place those orders verbatim. The daemon never re-sizes or re-prices
  a tokened reduction. It refuses with `position_changed` or
  `beyond_worst_price`. A retry with the same `request_ref` sends nothing
  twice. The pricing allowance is `[order_limits].reduce_allowance_pct` and
  `reduce_option_allowance_pct` in `risk-policy.toml`.

## Automatic authority

The standing mandate lets Desk's controller send orders without a
confirmation for each one. The `desk.authority.*` methods are dispatched, and
`desk.execution.submit` enforces the mandate on the production write path.

### Mandate contract

- **Who authorises.** Only a device-signed mandate. Canary verifies the
  signature against the device keys pinned in its risk constitution
  ([risk-policy.md](risk-policy.md), `[desk_device]`), in a signing domain of
  its own. The model, MCP, chat, schedules and Desk's AUTO mode grant nothing.
- **Scope.** The scope lasts until the mandate is disarmed or downgraded:
  - `off`;
  - `protect`: protection and reductions;
  - `full`: protection and reductions, plus stock additions.

  A control change can only restrict. Desk's MANUAL mode pauses the mandate,
  and resuming needs reconciliation.
- **What the signature covers.** The account and mode, the store's authority
  epoch, the maximum scope, the hash of the controller's capability, the
  generation, and the terms. The terms are submission-time midpoint, IBKR
  Adaptive, DAY and existing policy. The mandate delegates rule selection to
  Desk's deterministic controller. Canary establishes no strategy signal.
- **When it lapses.** A replaced store invalidates old signatures. A restart
  keeps the scope but clears the running state until a reconciled controller
  presents a new request. A confirmation replay cannot rearm a revoked
  mandate.
- **No new budget.** Existing policy stays binding: cash, commitments, margin
  and exposure warnings.
- **Orders.** Adaptive priority is a Desk setting: Patient, Normal or Urgent.
  Normal is the approved initial value. An unsupported Adaptive request is
  withheld, with no plain-limit or market fallback. A settings change never
  reprices an order already sent.
- **Private capability.** The methods are reached only through the Go
  client, outside the CLI and MCP. The controller capability therefore never
  appears in argv, a browser or model output.
- **The fence.** The wire guard reads the mandate again under the wire lock
  before the first byte ("What submit refuses" above).

### A breach of the mandate holds full scope

After a loss brake, automatic additions come back only through a review.
The hold reads a breach of the mandate, not the latch of the `[capital]`
drawdown ladder ([risk-policy.md](risk-policy.md); `readDeskAuthority`).

- A breach episode holds a full mandate at protection (`held_by:
  "mandate_breach"`). It stays there until the owner confirms full again on a
  device. That confirmation is refused while the episode is open or while the
  verdict cannot be measured.
- The breach is stored before the snapshot is published. A breach that
  happens while Desk is offline therefore stays held after a restart.
- Protection and reductions keep running. The hold never touches manual
  trading.
- The `[capital]` drawdown brake and the mandate's gate still judge every
  risk-adding order at the order gate, manual or automatic.

## Prepared proposals

A backend (Desk) prepares one exact close or reduce proposal and keeps a
private reference to it. It shows the owner the preview Canary returned, then
submits that same preview once. A cash sweep order or a leveling conversion is
prepared the same way.

The surface is `canary proposals` with `prepare`,
`submit --prepared-ref-stdin` and `prepared-status`. It has no MCP tool. The
code is in `proposal_prepared.go`, `proposal_readiness.go` and
`decision_log.go`.

### Handoff contract

- Prepare runs full revalidation, the ordinary preview and the broker's WhatIf
  (IBKR's dry run of an order's margin and commission). It returns
  `prepared_ref` only after the binding is durable. The raw order token never
  leaves Canary.
- `prepared_ref` is an authorising capability. Keep it out of browser
  payloads, URLs, logs and argv. The owner's approval is bound to the exact
  preview, the account and mode, the key and revision, the preparation ID,
  the draft fingerprint and the expiry.
- Submit takes no quantity override and no client draft. It revalidates
  everything current, then places the order with the original token. The
  token lasts at most ten minutes (`orderPreviewTokenTTL`) and is never
  renewed. Changed or expired evidence needs a newly reviewed preparation.
- A reference sends at most once, across concurrent requests and restarts.
  A consumed reference never sends again, even after an uncertain result, a
  freeze, an expiry or a lost reply. The caller keeps an uncertain outcome
  for review. Accepted means the transport result, not a broker
  acknowledgement.
- Status reads local state only. Prepared means unconsumed, not eligible. A
  missing or unreadable record must never be read as unused.
- A leveling repayment of several conversions is one bundle behind one
  reference; see [currency-leveling.md](currency-leveling.md), "One approval
  per loan".

### Readiness

Every served row, and every refused preview, prepare or submit, carries
`readiness`. It is derived at read time, never stored, and authorises
nothing. Its `code` is the first class that matches, in this order:
`not_executable`, `trading_frozen`, `broker_unavailable`, `halted`,
`market_closed`, `spread_too_wide`, `quote_unusable`, `opening_window`,
`ready`.

- An order priced off the live session (a patient limit, or a trail without
  an initial stop) is refused before any broker request while the regular
  session is closed.
- `default_send_at` is the open plus 15 minutes for options and 5 for
  stocks.
- At a stress open, the options offset is 30 minutes for `budget_reduction`,
  `theta_hygiene`, `risk_reduction`, `cash_sweep` and `mandate_reduction`
  rows. A sweep row's bill is not an option, so it keeps 5. Loss exits,
  expiry closes and trailing stops keep 15 even at a stress open. The
  constants are in `proposal_readiness.go`.
- `queueable` marks the rows that
  [queued-authorisations.md](queued-authorisations.md) may carry.

A preview, a prepare and a queue prepare each rebuild the book before they
answer. For a row that is not a cash-sweep or currency-leveling row, the
rebuild keeps the cash rows and statuses the last rebuild served. It does not
ask the broker again for bill lines, quotes and the currency ledger. This
holds only while they are no older than a served row may be to be acted on
(twice the proposal refresh cadence), and while the session and policy are
unchanged (`proposal_cash_carry.go`). A submit, a queued send, a cash row's
own preparation and every refresh compute them.

Each preview, prepare and submit appends one line to `events.jsonl` beside
daemon.db. A line never carries a token, a reference or an account number.
No decision reads the log.
