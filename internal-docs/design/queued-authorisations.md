# Queued authorisations

A queued authorisation is an order the owner signs now for Canary to send
later. The owner signs through Desk, the owner's separate console that drives
Canary. Canary holds the order and sends it itself inside a window the owner
signed, and only after it passes every gate a manual submit passes. The clock
only chooses when to send; the owner's signature is the authority (owner
decisions #26–#31). If Canary or the Gateway (IBKR's connection that Canary
trades through) is down, nothing sends.

The surface is `canary proposals queue` with `prepare`, `arm`, `cancel`,
`list` and `status` (RPC `trade.proposals.queue_*`). It has no MCP tool. The
terms come in versions 1 to 5. The code is in `proposal_queue.go`,
`owner_order_queue.go`, `owner_exit_plan.go` and their executors.

## Authority

- **Prepare** fixes the terms and sends nothing. It returns the terms, their
  `terms_digest` and a private reference, `queued_ref`. Canary stores only
  the reference's hash. Keep the reference out of browser payloads, URLs,
  logs and argv.
- **The signature covers every byte of the terms.** Desk and the companion
  refuse terms that carry a field they do not know (`queue_terms_unknown`).
  The companion is a signing device enrolled with Desk (its key sits in the
  risk policy's `[desk_device]`). So a new field in `QueuedAuthTerms` must
  reach Desk and the companion first. The companion signs in its own domain
  (`desk-companion-queue-v1`), so a queue signature never stands for an
  immediate order.
- **Arm** is refused when:
  - the digest does not match;
  - the reference is missing or forged;
  - the record is no longer prepared, or cannot be read;
  - the account or mode differs;
  - proposal submit is disabled, for version 1 terms only;
  - another live intent exists for the same contract and side (see "One
    live intent per contract and side" below);
  - a pre-authorised record exists for the row
    (`automatic_submission_pending`);
  - more than ten minutes have passed since prepare (`queuedArmWindow`). The
    record then expires as `not_armed`.

  Armed terms are immutable.
- **Canary does not verify the signature.** Desk verifies it, with the
  companion key or a passkey. Desk also holds the reference, which is the
  capability that arms. Canary stores the signed envelope for audit only. A
  process that can read Desk's private store could therefore arm a prepared
  record inside its ten minutes, on terms Canary prepared. This same-user
  risk is accepted.
- **Cancel** only withdraws authority, so any origin may ask. The origin is
  recorded. `--prepared-only` never withdraws a queue that was confirmed in
  the meantime; this is what closing a review with "Not now" relies on
  (owner decision #43).
- **The send** uses origin `daemon-owner-queued`. Canary accepts it only
  while the executor holds the grant for that live record under
  `brokerWriteMu`.
- A queue gives no authority to a rule, a schedule or an agent. Queue state
  is not proof of protection or of a fill.

## Version 1 terms

Version 1 queues rows that Canary's own rules propose. Only reductions from
the [budget governor](budget-governor.md), theta hygiene and issuer trims
qualify (`readinessQueueBuckets`). Each is a single-contract DAY limit. It is
queued only while the session is closed or inside its opening offset (the
wait after the open, under **Window** below). Loss exits need a live bid and
are never queued.

- **Quantity:** the smaller of the signed maximum and the row's current
  quantity.
- **Price:** set at the send from a fresh, live, two-sided quote. It is
  halfway from the mid to the bid, never past the row's mark moved 25%
  against the order (`queuedConcession`, `queuedWorstMove`), inside the
  protection policy's `max_spread_pct_of_mid` for the bucket
  (`queuedSpreadLimit`).
- **Window:** one hour from the regular open plus the offset, never past the
  close. The offset is 15 minutes for options and 5 for stocks. At a stress
  open it is 30 for options. A stress open is an open while the regime stage
  the Rulebook holds in force (its latched stage,
  [regime-calibration.md](regime-calibration.md)) reads confirmed stress
  (`proposal_readiness.go`).
- **Revalidation:** the send revalidates by key, not by revision. It checks
  that the row terms, the policy and Rulebook fingerprints, the position, the
  account and the mode are the same. A row's revision may change many times
  at the open; that alone never cancels the record.

## Owner orders (version 2)

Version 2 lets the owner queue an Add, Buy, Reduce or Close as an exact stock
or single-leg option order. It is priced at the midpoint at send time, within
a signed maximum buy price or minimum sell price (`worst_price`). Version 1
records keep their terms.

- Outside the cap or floor, the order waits. It expires unsent when its
  window ends.
- A SMART-routed stock or ETF goes as Adaptive Normal. Anything else goes as
  a plain limit (`queuedOwnerAdaptivePriority`). On the immediate order path,
  a request for Adaptive on an option, a combination or a direct-exchange
  listing is refused before the broker.
- At send time, the check that admits the order runs under the broker write
  lock and rechecks cash, positions, policy and order inventory. Future queues
  not yet attempted reserve no cash and do not block each other. Attempted,
  uncertain and actual orders remain commitments. A manual Add has no such
  exemption.
- A full-position stock stop (`full_position`) has no queue expiry. It stays
  queued until broker acceptance, an owner cancel or a confirmed flat
  position, which ends the mandate for good. Afterwards the protective-stop
  guard may resize only this mandate's own order. It never resets or loosens
  the broker trail. If the order's identity, or the evidence of how far the
  broker's trail has ratcheted its stop, is missing, the work holds.

## Exit plans

An exit plan (versions 3 to 5) is the owner's signed exit for one held long
call. It has two parts. The first is an optional first sale of part of the
position. The second is a trail on the underlying stock, which sells what is
still held when the stock falls back to the trail's stop line. The broker
only ever sees plain DAY limit sells in regular hours, and nothing rests
overnight. A put is refused (`queue_right_unsupported`).

- **Signed terms.** The plan carries a `trail` (`trail_percent` and
  `initial_stop_price`). It may carry a `first_sale` below the held quantity,
  with or without a `min_price`. It sets a wait: `wait_minutes` after the
  open, or `start_in_minutes` for a plan signed during the session. The
  limits are `queuedPlanMax*` in `owner_exit_plan.go`. The owner signs one
  `plan_digest` over the first-sale and trail records, and arm takes all of
  them or none.
- **The stop line.** The trail is signed as a percentage. Canary works out
  the stop from the stock's high after the signature:
  `max(initial_stop_price, high × (1 − trail_percent/100))`. The line never
  falls.
- **Firing.** The trail fires on two midpoint reads at or below the line, at
  least five seconds apart (`queuedTrailConfirmAfter`), so one bad print
  never sells. A stale, one-sided or missing quote, a down link or a halt
  leaves the trail unwatched (`stock_quote_unusable`). It never fires because
  a price is missing. The trigger is latched and survives a restart.
- **No overselling.** Firing withdraws a first sale not yet sent, and cancels
  a working one, before the trail sells. One trail order works at a time,
  and never for more than the position held.
- **The sale.** The trail sells what is held, with no minimum price, inside
  the signed option spread limit. It prices at the mid, then halfway to the
  bid, then at the bid (`trailSaleSteps`). After a broker reject it sends
  again. An unclear send is never resent.
- **Wide quote.** Once the line is crossed, the sale always works an order.
  On a quote wider than the signed limit, it rests at the mid and goes no
  lower than `mid × (1 − max_spread_pct_of_mid / 200)`. The first sale still
  refuses a wide quote.
- **Adding to the position never withdraws the plan.** A `whole_line` trail
  sells everything held, including contracts bought later.
- **Holds.** Every queue hold applies to a trail, and none cancels it. The
  drawdown brake and a sell-only state do not hold a sale that only reduces
  the position. If the protection policy changed since signing, an unfired
  trail stops until the plan is signed again (`queue_policy_changed`). A
  trail that has already fired sells on its signed terms.
- **Stress open.** A stress open delays only the first sale. The trail is a
  protective exit and keeps the plan's own wait.

### Carrying over sessions (version 4)

From version 4, an exit plan can carry over sessions, valid for a number of
days or GTC. `validity` is `day` (the default, as in version 3), `Nd` or
`gtc`.

- The signed `valid_until` is the last session watched. It is never past the
  option's last trading day.
- The signed `resume_wait_minutes` delays each later session by the ordinary
  opening offset.
- The trail watches only while the regular sessions of both the option and
  the stock are open. If the calendar cannot say, it does not watch
  (`queue_session_unknown`).
- A stock that opens under the line sells after the resume wait.
- The first sale stays a first-session action.
- A sale left at the broker from an earlier session is settled first, from a
  complete open-order read and the position, before anything is sold again.
- A trail that only watches is not a live intent. A mandate reduction, a
  protection row or the owner's own reduce goes through beside it. A hand
  order holds a plan's sale only when it is on the plan's own option.

### A cut level with its stop level (version 5)

Version 5 uses a fixed cut level with a stop level beneath it. The cut level
does not fire when the stock touches it. It sells after two five-minute
closes under it. The stop level beneath it sells at once.

- `trail.cut_price` replaces `trail_percent`, and `initial_stop_price` is the
  stop level beneath it. Neither level follows the stock.
- Two consecutive five-minute closes under the cut level fire the plan
  (`queuedCutCloses`, `queuedCutPeriodMinutes`, signed in every record). A
  close at or above the level starts the count again. So does a period with
  no usable read near its end.
- The plan's own count sells. The `cut` that `market.read` shows is a
  reading only.
- A cut plan lasts one session. A cut plan with a validity is refused.
- A build that does not know a terms version never executes the record.

## Execution

- A record this build cannot fully read, or whose terms no longer hash to
  their digest, ends unsent (`record_unreadable`).
- **Holds** make the record wait:
  - `market_closed`, `trading_frozen`, `halted`, `quote_unusable`,
    `spread_too_wide`, `broker_unavailable`, `worst_price`;
  - `hand_order_working`: an order was placed or modified outside Canary's
    gate since the arm;
  - `config_automation_paused`: config.toml runs `[trading]`, `[auto_trade]`
    or `[rulebook]` on defaults (owner decision #42).

  A failed refresh holds, even when an older snapshot is at hand.
- **Cancels** end the record:
  - a changed position, row, row terms, policy or account;
  - a disabled fast path (proposal submit switched off), for version 1
    terms only;
  - a rejected WhatIf (IBKR's dry run of an order's margin and commission);
  - a draft outside the signed terms;
  - the owner's cancel;
  - the end of the window.
- **Never resent.** The intent is persisted before the broker call. A
  refusal before the first frame puts the record back on hold. Anything else
  is `send_outcome_unclear` and waits for reconciliation. A silent or
  erroring broker is not proof that an order was not sent, and a later
  acknowledgement outranks an earlier error. An order gone without a recorded
  end is `fill_unconfirmed`. It is never called unfilled.
- A cancel that arrives after the order reached the broker leaves it `sent`.
  Only `canary order cancel <order_ref>` stops it.

## One live intent per contract and side

An armed, held or sending record blocks every other row, queue, preview and
submit for its contract and side (`existing_reduction_intent`,
`queued_intent_exists`, `queued_order_working`). This includes its own row's
key. Only the executor's own send passes. Records of one exit plan may share
a contract and side. Such rows are served with `queued` and counted as
`counts.queued`, never as actionable.

A pre-authorised record is one Canary may place under the owner's arming,
after a notice and a veto window in which the owner can stop it (see the
[glossary](../../docs/docs/understand/glossary.md)). One that prices off the
regular session is due at `max(notice + veto window, open + offset)`. If it
is found due while the session is closed, it is rescheduled, not attempted.

Each transition appends a `trade_proposal_queued_event` in the record's own
transaction. No event or log line carries the reference, its hash or the
envelope. Final records are kept seven days (`queuedRetention`).

## Not built

- goodAfterTime at the broker (decision #31).
- An exact typed limit, and IBKR algo styles beyond Adaptive Normal.
- Canary verifying the companion's signature itself.
- Queue rows in status and restart checks (listed as phase 4).
