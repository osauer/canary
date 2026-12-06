# Queued authorisations

A queued authorisation is one order the owner signed that Canary holds and
sends itself inside a signed window, after every gate a manual submit passes.
For anyone changing the queue, its terms or Desk's review of them. State on
2026-12-06 10:13 CET: terms versions 1 to 5 are built (`proposal_queue.go`,
`owner_order_queue.go`, `owner_exit_plan.go` and their executors).

The clock only chooses when to send; the owner's signature is the authority
(owner decisions #26–#31, 2026-09-28). If Canary or the Gateway is down,
nothing sends. The surface is `canary proposals queue` with `prepare`,
`arm`, `cancel`, `list` and `status` (RPC `trade.proposals.queue_*`). It has
no MCP tool; agent tools stay read-only.

## Authority

- **Prepare** fixes the terms and sends nothing. It returns the terms, their
  `terms_digest` and a private `queued_ref`, of which Canary stores only the
  hash. Keep the reference out of browser payloads, URLs, logs and argv.
- **The signature covers every byte of the terms.** Desk and the companion
  refuse terms with a field they do not know (`queue_terms_unknown`,
  2026-09-28 20:30 CEST), so a new field in `QueuedAuthTerms` reaches them
  first. The companion signs in its own domain (`desk-companion-queue-v1`):
  a queue signature never stands for an immediate order.
- **Arm** is refused on a digest mismatch, a missing or forged reference, a
  record no longer prepared or unreadable, another account or mode, proposal
  submit disabled, another live intent for the contract and side, a
  pre-authorised record for the row (`automatic_submission_pending`), or
  more than ten minutes after prepare (`queuedArmWindow`; the record expires
  `not_armed`). Armed terms are immutable.
- **Canary does not verify the signature.** Desk verifies it (companion key
  or passkey) and holds the reference, the capability that arms; the
  envelope is stored for audit only. A process that can read Desk's private
  store could arm a prepared record inside its ten minutes, on terms Canary
  prepared. This same-user risk is accepted.
- **Cancel** only withdraws authority, so any origin may ask; the origin is
  recorded. `--prepared-only` never withdraws a queue confirmed meanwhile
  (closing a review with "Not now", owner decision #43).
- **The send** uses origin `daemon-owner-queued`, accepted only while the
  executor holds the grant for that live record under `brokerWriteMu`.
- A queue gives no authority to a rule, a schedule or an agent. Queue state
  is not proof of protection or of a fill.

## Version 1 terms

Rule rows: only governor, theta and issuer-trim reductions
(`readinessQueueBuckets`), as single-contract DAY limits, while the session
is closed or inside its opening offset. Loss exits need a live bid and are
never queued.

- Quantity: the smaller of the signed maximum and the row's current quantity.
- Price: set at the send from a fresh, live, two-sided quote, halfway from
  the mid to the bid, never past the row's mark moved 25% against the order
  (`queuedConcession`, `queuedWorstMove`), inside the protection policy's
  `max_spread_pct_of_mid` for the bucket (`queuedSpreadLimit`).
- Window: one hour from the regular open plus the offset, never past the
  close. The offset is 15 minutes for options, 5 for stocks, and 30 for
  options at a stress open, while the latched regime stage reads confirmed
  stress (owner decision 2026-09-30 12:35 CEST; `proposal_readiness.go`).
- The send revalidates by key, not revision: same row terms, policy and
  Rulebook fingerprints, position, account and mode. Revision churn at the
  open never cancels.

## Owner orders (version 2)

Owner decision 2026-10-10 21:37 CEST: queue Add, Buy, Reduce and Close as
exact stock or single-leg option orders, priced at the send-time midpoint
within a signed maximum buy or minimum sell price (`worst_price`). Version 1
records keep their terms.

- Outside the cap or floor an order waits, and expires unsent when its
  window ends. A SMART-routed stock or ETF goes Adaptive Normal, anything
  else as a plain limit (`queuedOwnerAdaptivePriority`). On the immediate
  order path, asking for Adaptive on an option, a combination or a
  direct-exchange listing is refused before the broker (2026-11-22 23:23
  CET).
- Admission runs under the broker write lock and rechecks cash, positions,
  policy and order inventory. Unattempted future queues reserve no cash and
  do not block each other; attempted, uncertain and actual orders remain
  commitments. A manual Add has no such exemption.
- A full-position stock stop (`full_position`) has no queue expiry. It stays
  queued until broker acceptance, owner cancel or a confirmed flat position,
  which ends the mandate for good. Afterwards the protective-stop guard may
  resize only this mandate's own order, never resetting or loosening the
  broker trail; missing identity or ratchet evidence holds the work.

## Exit plans

An exit plan (versions 3 to 5) is the owner's signed exit for one held long
call: an optional first sale of part of the line, and a trail on the
underlying stock that sells what is still held when the stock gives back to
its line. The broker sees only plain DAY limit sells in regular hours;
nothing rests overnight. A put is refused (`queue_right_unsupported`).

- **Signed terms.** `trail` (`trail_percent` and `initial_stop_price`), an
  optional `first_sale` below the held quantity, with or without
  `min_price`, and `wait_minutes` after the open, or `start_in_minutes` for
  a plan signed in the session. Limits: `queuedPlanMax*` in
  `owner_exit_plan.go`. The owner signs one `plan_digest` over the
  first-sale and trail records; arm takes all of them or none.
- **The line.** The trail is signed as a percentage; Canary works the stop
  out from the stock's high after the signature:
  `max(initial_stop_price, high × (1 − trail_percent/100))`. It never falls.
- **Firing.** Two midpoint reads at or below the line, at least five seconds
  apart (`queuedTrailConfirmAfter`), so one bad print never sells. A stale,
  one-sided or missing quote, a down link or a halt leaves the trail
  unwatched (`stock_quote_unusable`); it never fires because a price is
  missing. The trigger is latched and survives a restart.
- **No overselling.** Firing withdraws an unsent first sale and cancels a
  working one before the trail sells. One trail order works at a time, never
  beyond the held line.
- **The sale.** What is held, with no minimum price, inside the signed
  option spread limit: at the mid, then halfway to the bid, then the bid
  (`trailSaleSteps`). A broker reject sends again; an unclear send is never
  resent.
- **Wide quote.** Once the line is crossed the sale always works an order
  (owner, 2026-11-24 10:01 CET: "Yes, rest at mid"). On a quote wider than
  the signed limit it rests at the mid and goes no lower than
  `mid × (1 − max_spread_pct_of_mid / 200)`. The first sale still refuses a
  wide quote.
- **Adding to the line never withdraws the plan.** A `whole_line` trail
  sells everything held, later contracts included.
- **Holds.** Every queue hold applies to a trail and none cancels it. The
  drawdown brake and a sell-only state do not hold a sale that only reduces
  the line. A protection policy changed since signing stops an unfired
  trail until the plan is signed again (`queue_policy_changed`); a fired
  trail sells on its signed terms.
- **Stress open.** It delays only the first sale. The trail is a protective
  exit and keeps the plan's own wait.

### Carrying over sessions (version 4)

Owner, 2026-11-24 07:00 CET: "exit function refined with a GTC or x days
validity to be able to carry over". `validity` is `day` (the default,
version 3), `Nd` or `gtc`.

- The signed `valid_until` is the last session watched, never past the
  option's last trading day. The signed `resume_wait_minutes` delays each
  later session by the ordinary opening offset.
- The trail watches only while the regular sessions of both the option and
  the stock are open; if the calendar cannot say, it does not watch
  (`queue_session_unknown`). A stock that opens under the line sells after
  the resume wait. The first sale stays a first-session action.
- A sale left at the broker from an earlier session is settled from a
  complete open-order read and the position before anything is sold again.
- A trail that only watches is no live intent: a mandate reduction, a
  protection row or the owner's own reduce goes through beside it. A hand
  order holds a plan's sale only when it is on the plan's own option.

### A cut level with its stop level (version 5)

Owner, 2026-11-25: a cut "should not fire when it touches"; it sells after
"Two 5-minute closes" under it, with "the further level that sells at once"
beneath. Built on his instruction of 2026-11-28 18:39 CET.

- `trail.cut_price` replaces `trail_percent`; `initial_stop_price` is the
  stop level beneath it. Neither level follows the stock.
- Two consecutive five-minute closes under the cut level fire the plan
  (`queuedCutCloses`, `queuedCutPeriodMinutes`, signed in every record). A
  close at or above it, or a period with no usable read near its end, starts
  the count again. The plan's own count sells; `market.read`'s `cut` is a
  reading only.
- A cut plan lasts one session and is refused with a validity. A build that
  does not know a terms version never executes the record. Scenarios:
  `TestSimulatedTWSCutPlan*`.

## Execution

- A record this build cannot fully read, or whose terms no longer hash to
  their digest, ends unsent (`record_unreadable`, 2026-09-28 21:32 CEST).
- **Holds** wait: `market_closed`, `trading_frozen`, `halted`,
  `quote_unusable`, `spread_too_wide`, `broker_unavailable`, `worst_price`,
  `hand_order_working` (an order placed or modified outside Canary's gate
  since the arm) and `config_automation_paused` (config.toml runs
  `[trading]`, `[auto_trade]` or `[rulebook]` on defaults; owner decision
  #42). A failed refresh holds even when an older snapshot is at hand.
- **Cancels** end the record: a changed position, row, row terms, policy or
  account, a disabled fast path, a rejected WhatIf, a draft outside the
  signed terms, the owner's cancel, and the window's end.
- **Never resent.** The intent is persisted before the broker call. A
  refusal before the first frame holds the record again; anything else is
  `send_outcome_unclear` and waits for reconciliation. A silent or erroring
  broker is not proof of an unsent order, and a later acknowledgement
  outranks an earlier error. An order gone without a recorded end is
  `fill_unconfirmed`, never called unfilled.
- A cancel that arrives after the order reached the broker leaves it `sent`;
  only `canary order cancel <order_ref>` stops it.

## One live intent per contract and side

An armed, held or sending record blocks every other row, queue, preview and
submit for its contract and side (`existing_reduction_intent`,
`queued_intent_exists`, `queued_order_working`), its own row's key included
(review #41, 2026-09-28 21:32 CEST); only the executor's own send passes.
Records of one exit plan may share them. Such rows are served with `queued`
and counted as `counts.queued`, never as actionable.

A pre-authorised record that prices off the regular session is due at
`max(notice + veto window, open + offset)` and is rescheduled, not
attempted, when found due in a closed session.

Each transition appends a `trade_proposal_queued_event` in the record's own
transaction. No event or log line carries the reference, its hash or the
envelope. Final records are kept seven days (`queuedRetention`).

## Not built

- goodAfterTime at the broker (decision #31).
- An exact typed limit, and IBKR algo styles beyond Adaptive Normal.
- Canary verifying the companion's signature itself.
- Queue rows in status and restart checks (listed as phase 4).
