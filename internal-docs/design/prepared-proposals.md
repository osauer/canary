# Prepared proposal handoff

A backend (Desk) prepares one exact close or reduce proposal, keeps a private
reference, shows the owner the returned preview and submits that same preview
once; a cash sweep order or a leveling conversion is prepared the same way.
For anyone changing prepare, submit, the readiness object or the decision
log. Built (`proposal_prepared.go`, `proposal_readiness.go`,
`decision_log.go`; checked 2026-12-06 10:13 CET). The surface is
`canary proposals` with `prepare`, `submit --prepared-ref-stdin` and
`prepared-status`; it has no MCP tool.

## Contract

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

## Readiness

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
and no decision reads the log. A preview's, a prepare's and a queue prepare's
line also carries `steps_ms`: how long each step took (the proposal
revalidation as `resolve` with its `refresh_*` parts, then `contract`,
`position`, `quote`, `what_if` and the rest; names in `step_timing.go`).
Step names and milliseconds only. A refresh a caller asked for
(`canary proposals refresh`) writes a `proposal.refresh` line with the same
record; the background refresh writes none.
