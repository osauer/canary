# Desk automatic authority

The standing mandate under which Desk's controller may send orders without a
confirmation per order. For anyone changing arming, the mandate record or
the wire fence. From the owner's Desk interview, 2026-10-09 17:50 CEST. State
on 2026-12-06 10:13 CET, from the code: the `desk.authority.*` methods are
dispatched (commit a94829bf) and `desk.execution.submit` enforces the
mandate on the production write path (commit fa3529c6).

## Contract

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
  before the first byte ([desk-execution.md](desk-execution.md)).

## A breach of the mandate holds full scope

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

## Open

- Live commissioning needs the owner's authorisation; the build request did
  not give it.
- An entry-rule addition has no served path (`intent_not_served`).
