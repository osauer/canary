# Desk execution contract

The request and receipt contract through which Desk's controller sends
orders by Canary, the standing mandate that authorises them, and the prepared
proposal handoff Desk uses for a single reviewed order. For anyone changing
`desk.execution.*`, `desk.authority.*`, arming, the wire fence, prepare,
submit, the readiness object or the decision log. Agreed 2026-10-10 07:20
CEST on the owner's instruction. Types: `internal/rpc/desk_execution.go`.

## One machinery, two authorisations

- **Automatic (served since 2026-10-19).** `submit` with `automatic` carries
  the mandate's terms ID, the controller's private capability, generation
  and preferences hash ("Automatic authority" below).
  No addition may be listed before a protection or a reduction.
- **Manual batch (not served).** `submit` with `batch` is refused and
  `prepare_batch` is typed only. The agreed design: one device confirmation
  of exact terms, sent reductions, then protection, then additions (owner,
  2026-10-09 19:20 CEST).
- A daemon that does not report a method or authority in `capabilities` is
  unavailable for it. There is no fallback to another write path.

## What submit refuses

- `authority_changed`, before journaling: the mandate does not match
  Canary's own record (terms, capability hash, generation, preferences,
  running, armed scope, account). The wire guard re-reads it under the wire
  lock before the first byte.
- `class_mismatch`: Canary classifies each row itself. An addition needs
  scope `full`; an entry-rule addition (`intent.add`) is not built
  (`intent_not_served`).
- `owner_review`: the row goes to the owner, never under the mandate.
  Refused before journaling, so nothing is spent, and again at the wire
  (owner, 2026-10-19). `protection_owner_only`: a sale of a put on a
  hedge-listed index.
- Every item still passes policy, the hard drawdown brake, funding and
  margin. Desk may also branch on `drawdown_brake`, `episode_consumed`,
  `request_conflict`, `prior_outcome_unknown` and `proposal_changed`.

## Identity, journal and outcomes

- `request_id` is the idempotency key: the same ID and intent returns the
  original receipt; another intent under it is refused.
- `episode_id` is the consumption key: a journaled request consumes its
  episode whatever the outcome, so a refused row is never retried under a
  new request ID.
- Every item is journaled before anything can reach the broker
  (`desk_execution.go`). Outcomes: `accepted`, `refused` (nothing was sent),
  `unknown` (it may have been sent; resolved only by lookup). Lookup answers
  `absent` only from a readable journal with no request row.
- After an `unknown` item, later additions are not sent; protection and
  reductions still are.

## Reductions

- A limit or Adaptive reduction of a held long is admitted when it sells at
  most the position the broker's projection confirms, whatever else works on
  the contract (owner decision 2026-10-12 19:55 CEST;
  [risk-policy.md](risk-policy.md), "Delta-reducing exits", held-long exits).
- Reduce handoff (served since 2026-10-12): `trade_proposals.reduce_preview`
  and `reduce_portfolio_preview` return a token per order with exact terms
  and `price_bound`; the submits place them verbatim. The daemon never
  re-sizes or re-prices a tokened reduction. It refuses `position_changed`
  and `beyond_worst_price` (owner decision 2026-10-22 15:26 CEST, replacing
  the band around the reviewed mid). A retry with the same `request_ref`
  sends nothing twice. Pricing allowance: `[order_limits].reduce_allowance_pct`
  and `reduce_option_allowance_pct` in `risk-policy.toml`.

## Automatic authority

The standing mandate under which Desk's controller may send orders without a
confirmation per order. From the owner's Desk interview, 2026-10-09 17:50
CEST. The `desk.authority.*` methods are dispatched and
`desk.execution.submit` enforces the mandate on the production write path.

### Mandate contract

- **Who authorises.** Only a device-signed mandate. Canary verifies the
  signature against the device keys pinned in its constitution, in a signing
  domain of its own. The model, MCP, chat, schedules and Desk's AUTO mode
  grant nothing.
- **Scope.** `off`, `protect` (protection and reductions) or `full` (plus
  stock additions), until disarmed or downgraded. A control change can only
  restrict. MANUAL pauses it; resuming needs reconciliation.
- **What the signature covers.** Account and mode, the store's authority
  epoch, maximum scope, the controller capability's hash, the generation,
  and the terms: submission-time midpoint, IBKR Adaptive, DAY, existing
  policy. It delegates rule selection to Desk's deterministic controller;
  Canary establishes no strategy signal.
- **When it lapses.** A replaced store invalidates old signatures. A restart
  keeps the scope but clears Running until a reconciled controller presents
  a new request. A confirmation replay cannot rearm a revoked mandate.
- **No new budget.** Existing policy stays binding: cash, commitments,
  margin and exposure warnings.
- **Orders.** Adaptive priority is a Desk setting: Patient, Normal (the
  approved initial value) or Urgent. An unsupported Adaptive request is
  withheld, with no plain-limit or market fallback. A sent order is never
  repriced by a settings change.
- **Private capability.** The methods are reached only through the Go
  client, outside the CLI and MCP, so the controller capability never
  appears in argv, a browser or model output.
- **The fence.** The wire guard re-reads the mandate under the wire lock
  before the first byte ("What submit refuses" above).

### A breach of the mandate holds full scope

Owner decision 2026-10-10 07:51 CEST: after a loss brake, automatic
additions come back only through a review. Since 2026-10-31 (the owner's
instruction: one loss ladder, the mandate's) the brake read here is the
mandate's breach, not the `[capital]` ladder's latch.

- A breach episode holds a full mandate at protection (`held_by:
  "mandate_breach"`) until the owner confirms full again on a device, which
  is refused while the episode is open or the verdict cannot be measured.
- The breach is stored before the snapshot is published, so one that happens
  while Desk is offline stays held after a restart (2026-11-02 09:20 CET).
- Protection and reductions keep running. Manual trading follows the
  `[capital]` ladder's brake alone.

## Prepared proposals

A backend (Desk) prepares one exact close or reduce proposal, keeps a private
reference, shows the owner the returned preview and submits that same preview
once; a cash sweep order or a leveling conversion is prepared the same way.
Code: `proposal_prepared.go`, `proposal_readiness.go`, `decision_log.go`. The
surface is `canary proposals` with `prepare`, `submit --prepared-ref-stdin`
and `prepared-status`; it has no MCP tool.

### Handoff contract

- Prepare runs full revalidation, the ordinary preview and broker WhatIf, and
  returns `prepared_ref` only after the binding is durable. The raw order
  token never leaves Canary.
- `prepared_ref` is an authorising capability: keep it out of browser
  payloads, URLs, logs and argv. The owner's approval is bound to the exact
  preview, account and mode, key and revision, preparation ID, draft
  fingerprint and expiry.
- Submit takes no quantity override and no client draft. It revalidates
  everything current, then places with the original token, which lasts at
  most ten minutes (`orderPreviewTokenTTL`) and is never renewed. Changed or
  expired evidence needs a newly reviewed preparation.
- A reference sends at most once, across concurrent requests and restarts.
  A consumed reference never sends again, also after an uncertain result, a
  freeze, an expiry or a lost reply; the caller keeps an uncertain outcome
  for review. Accepted means the transport result, not a broker
  acknowledgement.
- Status reads local state only. Prepared means unconsumed, not eligible. A
  missing or unreadable record must never be read as unused.
- A leveling repayment of several conversions is one bundle behind one
  reference; see [currency-leveling.md](currency-leveling.md), "One approval
  per loan".

### Readiness

Every served row and every refused preview, prepare or submit carries
`readiness` (2026-09-28 16:25 CEST). It is derived at read time, never
stored, and authorises nothing. The first matching class sets `code`:
`not_executable`, `trading_frozen`, `broker_unavailable`, `halted`,
`market_closed`, `spread_too_wide`, `quote_unusable`, `opening_window`,
`ready`.

- An order priced off the live session (a patient limit, a trail without an
  initial stop) is refused before any broker request while the regular
  session is closed.
- `default_send_at` is the open plus 15 minutes for options, 5 for stocks.
  At a stress open the options offset is 30 minutes for `budget_reduction`,
  `theta_hygiene`, `risk_reduction`, `cash_sweep` and `mandate_reduction`
  rows (owner decision 2026-09-30 12:35 CEST, narrowed to the first four by
  the reviewer decision of 13:18; a sweep row's bill is not an option and
  keeps 5). Loss exits, expiry closes and trailing stops keep 15: a stop is a
  stop. Constants: `proposal_readiness.go`.
- `queueable` marks the rows [queued-authorisations.md](queued-authorisations.md)
  may carry.

A preview, a prepare and a queue prepare rebuild the book before they answer.
For a row that is not a cash-sweep or currency-leveling row, that rebuild
keeps the cash rows and statuses the last rebuild served instead of asking
the broker for bill lines, quotes and the currency ledger again, as long as
they are no older than a served row may be to be acted on (twice the
cadence) and the session and policy are unchanged
(`proposal_cash_carry.go`). A submit, a queued send, a cash row's own
preparation and every refresh compute them (owner instruction 2026-12-14
07:49 CET).

Each preview, prepare and submit appends one line to `events.jsonl` beside
daemon.db. A line never carries a token, a reference or an account number,
and no decision reads the log.
