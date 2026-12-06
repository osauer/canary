# Desk execution contract

The request and receipt contract through which Desk's controller sends
orders by Canary. For anyone changing `desk.execution.*`. Agreed 2026-10-10
07:20 CEST on the owner's instruction. State on 2026-12-06 10:13 CET, from
the code: `capabilities`, `lookup` and `submit` with the automatic
authorisation are served; the manual batch is not. Types:
`internal/rpc/desk_execution.go`.

## One machinery, two authorisations

- **Automatic (served since 2026-10-19).** `submit` with `automatic` carries
  the mandate's terms ID, the controller's private capability, generation
  and preferences hash ([desk-automatic-authority.md](desk-automatic-authority.md)).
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
