# Alerts and Regime production contract

How a daemon-owned fact becomes an inbox row and a Web Push on the paired app.
Read before changing an alert producer, the app's inbox or push delivery.
State: in force since the owner's decision of 2026-07-22.

## Who owns what

- `daemon.db` is the only authority for source evaluations, Regime
  publications, alert episodes, occurrence identity and lifecycle.
- The app's private `state.json` is the only authority for the inbox, the
  unread cursor, the notification mode, delivery attempts, receipts and
  delivery health. The app never opens `daemon.db`.
- The daemon sends classified, redacted candidates with a closed presentation
  code. The app maps the code to fixed copy and never recomputes severity,
  escalation or recovery. Producer text never enters a notification.
- Account and broker mode are bound into an opaque scope. Raw account, order,
  symbol, target and subscription identities never appear in public output.
- An alert grants no trading authority.
- A store failure, an invalid transition, an older snapshot, corrupt app state
  or a full ledger fails closed. Neither side falls back to a second path.
- One gap is not an invalid transition (2026-09-25 19:25 CEST): a new
  occurrence key without escalation proves the prior occurrence recovered
  between two polls, and the app closes it as `unobserved_recovery`. Refusing
  such snapshots held intake shut for every source from 2026-08-15.

## Delivery gate

The first current observation of a source in a scope sets its baseline.
Conditions already active then show as `cutover_existing` and are never
pushed. A scope change is not a recovery and creates no delivery work.

An occurrence is pushed only when all of these hold:

- its source has a baseline in the current scope;
- it is open or a daemon-qualified escalation, and still in the snapshot;
- its severity is allowed by the current notification mode, and was when the
  occurrence was first recorded;
- its own source row is covered, current and inside its freshness deadline;
- the target is active and has no accepted receipt for it;
- the ledger can reserve the attempt, and subscription, keys and sender exist.

The gate is per source. An empty candidate list means clear only when the
whole expected source set is complete and current. Stale or partial evidence
can keep a condition as context but never authorises a push or a recovery.

| Operator choice | Stored value | New occurrences that may push |
|---|---|---|
| Off | `none` | none |
| Action required | `act_only` | `act`, `urgent` |
| Watch + action | `watch_and_act` | `watch`, `act`, `urgent` |

`observe` is always inbox-only. Raising the mode later does not arm an
occurrence recorded while suppressed.

## Delivery, proof and unread

- Delivery identity is scope, occurrence and target. The app reserves before
  sending and records at most one accepted receipt.
- Retryable failures wait 1, 5 and 15 minutes; a fourth is terminal. A
  rejection is not retried. A crash between confirmation and stored outcome is
  `interrupted_uncertain`.
- Health (`healthy`, `degraded`, `unavailable`, `overflow`) is derived from
  every active target, so one success cannot hide another target's failure.
- A push-service acceptance proves transport only. A push is witnessed only by
  a device receipt (`displayed`, `opened`) posted to `POST /api/push/ack`.
- The app relays a redacted proof over `alerts.delivery_proof`; the daemon
  serves it as `push_delivery` in `status.health`. The daemon never sends a
  push. `canary app push-test` sends a diagnostic that enters no ledger.
- Owner note, 2026-09-22: phone delivery may come to belong to another app
  such as Desk. A recorded daemon alert means registry publication only.
- The unread count is the contiguous range above one read-through cursor
  shared by all paired devices. The app acknowledges only a complete set it
  rendered. Unread current occurrences are never compacted away.

## Producers

The fixed set is Stress, Regime, Rulebook, risk policy, Protection, order
integrity, reconciliation, governance and Data Health. A source is covered
only when it can express both an active fact and a trustworthy negative.

- Stress: a failed required source makes the result unknown, never a clear.
  Its wire `source` stays `canary` because the value keys retained records.
- Regime opens only from producer-qualified stress states.
- [Rulebook](trading-rulebook.md) coverage is per rule (operator decision
  2026-08-03 11:24 CEST): a degraded input un-covers only the rules resting on
  it, disclosed as `uncovered_rules`. Forged or expired snapshots stay
  source-fatal.
- Manual TWS orders and unmatched API orders are reported as outside
  authority, never adopted.
- Risk policy, reconciliation and governance consume the daemon's normalised
  evaluation. This path does not activate risk-policy v4 reminder policy that
  is still shadow or inactive.
- Startup, expected `not_due` and disabled services are not Data Health
  outages.

## Rollback rule

Turn the app mode to Off at once if the system pushes from stale or uncovered
evidence, aliases account scopes, leaks private identity, duplicates an
accepted receipt, loses lifecycle or unread state, or hides a failed target.
Off stops new pushes and deletes nothing.

Related: [architecture](../../docs/docs/internals/architecture.md),
[sensors](../../docs/docs/understand/sensors.md),
[storage](../../docs/docs/internals/storage.md).
