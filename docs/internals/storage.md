# Storage

Updated: 2026-12-30 08:51 CET

The daemon keeps its durable state in one local SQLite file, `daemon.db`,
through a pure-Go driver inside the `canary` binary. After a restart the
daemon must know which state was current, which evidence supported a decision,
which preview tokens were spent, and how far broker order IDs had advanced.
This page is for someone changing storage code (`internal/daemon/corestore`)
or recovering a daemon that refuses to start.

> One daemon writes durable runtime state. Every other process reads it
> through typed daemon calls. Human-authored policy and original broker
> statements keep their own sources of record.

## What the daemon owns

[![What the daemon storage layer owns and what remains outside it](../../site/diagrams/storage-overview.svg)](../../site/diagrams/storage-overview.svg)

`daemon.db` holds current state, events, observations, order-safety records
and views of the broker's statements; [the data model](#the-data-model) says
what a row of each means.

Policy files, the Flex XML statements, the preview signer key, the app's
state and the recovery material stay outside the database because they have
other owners; [Architecture](architecture.md) lists each location. The app
never opens `daemon.db`, and no product read uses recovery material.

A lock beside `daemon.db` stops a daemon on another socket path from writing
the same file. A second socket alone does not isolate a stack;
[Architecture](architecture.md#running-more-than-one-instance) lists what
does.

SQLite fits because exactly one process on one machine writes, and one
transaction can commit state, evidence, a spent token, an order-ID floor and
an event together. Several writers or hosts would need a different design.

## The data model

[![Physical entity relationships in daemon.db schema version 14](../../site/diagrams/sqlite-data-model.svg)](../../site/diagrams/sqlite-data-model.svg)

The diagram shows schema version 14; the canonical definition is
`internal/daemon/corestore/schema.go`, and the diagram build fails when the
two disagree. Solid lines are SQLite foreign keys. Dashed lines are
relationships only Go code enforces.

| Question | Tables | One row means |
|---|---|---|
| What is true now? | `state_documents`, `statement_files`, `statement_equity_days`, `statement_records`, `statement_metadata` | The latest accepted revision, or the selected statement row, for one scope and kind. |
| What did the software observe or decide? | `event_log` | One immutable event with its original JSON payload and digest. A week after an order closes, the broker's repeated answers about it are trimmed to the first, the last and one a day. The broker's statements establish execution separately. |
| What was measured? | `observations` | One retained measurement from a named source, with its time, provenance and whether it may support a live decision. |
| What must never be reused or move backwards? | `broker_scopes`, `consumed_preview_tokens`, `order_id_floors`, `order_events` | A broker route, a spent token, an order-ID floor, or an order-lifecycle fact such as the event written before each transmission. |
| What did the broker report? | Flex XML plus the `statement_*` and `statement_*_versions` tables | The exact file versions and the current and historical rows derived from them. The newest report decides a row's current content. A version is stored when its content first appears and whenever a restatement changes it; an unchanged repeat is not stored. |
| Which earnings dates were published? | `earnings_events` | One provider's date for one symbol, updated in place and never deleted. |

Rules a change must respect:

- Safety-critical identities and irreversible facts are relational columns
  with keys, constraints and append-only triggers. Varied snapshots are JSON
  documents, each kind with its own payload version and typed migration.
- An event is never rewritten to fit a new shape. A new payload version keeps a
  compatible reader or feeds a new projection.
- An event may have one row in a projection table (`regime_decisions`,
  `rule_transitions`, `stress_transitions`, `capital_events`,
  `risk_policy_events`, `proposal_outcomes`, `order_events`). Most history
  readers still load `event_log` JSON; the projections are not the read path.
- State and its event or observation commit in one transaction, but no key
  joins the rows. The same holds for current statement rows and their
  immutable versions.
- A statement `scope_key` includes the Flex query's opaque generation, so
  output from a retired query cannot certify its replacement.

## Writing and reading data

### Commit a state change

1. Validate scope, payload, source metadata and the expected current revision.
2. Update the `state_documents` row and append the `observations` or event row
   in one transaction.
3. Advance the write counter and commit.
4. Write and fsync `daemon.db.head`, the file outside the database that
   records the newest accepted counter, before publishing the new value in
   memory and over RPC.

`daemon.db.head` holds two records, each with a checksum. Step 4 overwrites the
older one in place, so a write cut short by a power loss leaves the other whole.
The start uses the newest whole record: the commit being saved, or the one
before it. A start that finds one record damaged says so in the log as a warning.
The file is one JSON value whose `head` field is the first record.
Canary 5.1.2 and older read only that field, which is at most one commit
behind, and replace the file with a single record that this build takes over.
They refuse a file with a damaged record until this build has started once and
written both again.

If step 4 fails, the commit stands but the store marks itself unhealthy and
withholds the new value. Every later write stays blocked while a background
check, under the writer lock, re-verifies structure, foreign keys and payload
hashes and then writes the current head. Only a fully passing check lifts the
block. Busy, read-only, full-disk, I/O, corruption and rollback failures stay
blocked until a restart or a verified recovery.

### Protect a broker transmission

Before an order is sent, one transaction binds the exact broker route, records
the spent preview token, advances the order-ID floor, and appends the
pre-transmit event. If the transaction fails, nothing is sent. No policy file,
dashboard or other file can stand in for this record.

### Read current and historical data

| Need | Supported path |
|---|---|
| Current state | A typed daemon RPC. A new view needs a defined contract before it gets a query. |
| Rules or equity history | `canary rules history`, `canary recon equity`. Regime and Stress history are internal evidence without a command. |
| Orders | `canary orders open`, `canary orders history`, `canary order status`. The broker's statement remains execution truth. |
| Edge review | `canary edge`. It serves a published snapshot and starts no broker or Flex work. |
| Forensic SQL | Stop the daemon and open the file read-only, or use a verified backup. Table shapes can change with any release. |

Keep `sqlite3`, notebooks and other tools away from the live file. While the
daemon runs SQLite refuses them as `database is locked`, and copying
`daemon.db` alone misses committed changes that are still in the write-ahead
log (WAL).

## Durability and recovery

### Normal operation

- The store uses WAL, foreign keys, `synchronous=FULL` and one serialized
  connection, so an unbounded read delays a broker-critical write: every
  production read needs a limit and an index.
- The connection holds SQLite's exclusive lock while it is open, and the WAL
  index lives in the daemon's memory, not in a shared `daemon.db-shm` file, so
  no other process can hand the daemon an older index. Only an `immutable=1`
  open succeeds from outside; it ignores the WAL.
- If another process holds a `daemon.db-shm` at startup, the daemon does not
  start and the `start:` log line names that process.
- The lock has a gap: when the daemon replaces a connection SQLite reported
  unusable, the lock is released for a moment. A process that opens the file
  then keeps the new connection out, and broker writes stay blocked until a
  restart.
- Once a second the daemon looks for traces of an outside opener: a
  `daemon.db-shm` that appears, or a WAL removed or replaced while its own
  connection is unchanged. Either blocks broker writes with `outside_opener`
  until a restart, and the files are copied to
  `damaged/outside-opener-<time>/`.
- SQLite copies the WAL back into the database (a checkpoint) once it holds
  8,000 pages, so `daemon.db-wal` stays at about 33 MB while the daemon runs.
  One large transaction can make it longer; a `journal_size_limit` of 64 MiB
  cuts it at the next reset. An orderly stop folds the log in and removes it.

### Startup gate

Storage is verified before the daemon serves its socket, starts a scheduler or
connects to the broker. The check covers file types and modes, the application
ID and schema version, the checksummed migration ledger, the exact table,
index and trigger inventory, `quick_check`, foreign keys, the `daemon.db.head`
counter, and digests of selected payload columns. A database with no
`daemon.db.head`, or with one that has no whole record, does not start.

A machine clock set back does not stop the start for stored currency rates,
borrow fees and earnings dates. An entry dated after now is dropped, the log
says how many were, and the source is asked again. A borrow fee from TWS is
asked for again after 15 seconds, and an earnings source whose last request
failed after its full wait; the others are asked at the next read. An entry that
is broken as well still stops the start.

The earnings evidence you reviewed yourself (terminal evidence) still stops the
start when it is dated after the clock, because dropping it could revive an
entry you revoked. Correct the computer's date and time, then start Canary
again.

The short-sale threshold and trading-halt lists from those minutes are dropped
in the same way. Daily series for the market regime are asked for again and
kept as the fallback if the source does not answer.

### Schema upgrades

A new installation is created at the binary's schema version. An existing
database at the same version is validated, a newer one is refused, and an
older one is upgraded without touching the published file: the daemon takes a
verified backup at the current head, applies the ordered migrations to a
candidate file in the same directory, runs the full startup check on it, and
publishes it atomically. A small fsynced manifest carries the upgrade phase
across a crash. A failed or ambiguous upgrade stops startup; nothing is
repaired or restored automatically. A migration's checksum is immutable once
released.

### When broker writes block on a missing commit

`canary status` reads `daemon_storage_unavailable` with `lost_write`, and the
daemon log has a `persistence latched fail-closed (lost_write)` line. The
daemon keeps serving reads and sends nothing until it restarts. It copies the
database, WAL and `daemon.db.head` to `damaged/lost-write-<time>/` and the log
names the folder. That copy is the only record of the page images, because the
next open folds the WAL into the database.

Read the copy only with `sqlite3 "file:daemon.db?immutable=1"`; any other open
can fold and empty its WAL. Never open the live `daemon.db` with `sqlite3`.
Confirm the folder exists, then run `canary restart`. The startup check below
still has the last word.

### Recover from a failed startup check

A damaged or rolled-back `daemon.db`, a missing or unreadable `daemon.db.head`
watermark, or a preview signer key that does not match the database's authority
generation stops the daemon before it serves its socket. Order-safety state
(consumed preview tokens, order-ID floors, open order chains) must never roll
back.

A saved Flex report that no longer reads does not stop the daemon. It starts
without that report and names the file in `canary status`; reconciliation,
performance reporting and Edge are marked incomplete until you restore the
file from a backup or move it out of `~/.local/state/ibkr/statements/`.

One case repairs itself. When the startup check finds damaged pages or
content, the daemon first copies the damaged files into
`~/.local/state/ibkr/damaged/`, then rebuilds the database row by row. It
replaces the file only when all of these hold:

- every row of every table copied, except state documents the daemon fetches
  again on its own (public calendars, chart, regime and gamma caches, trading
  halts);
- the rebuilt file passes the same integrity and content-hash checks as a
  normal start;
- its write head is not older than `daemon.db.head`.

The daemon log then names what was dropped and where the damaged copy is.
Anything else, including a damaged order, receipt or decision record, keeps
the daemon stopped and follows the steps below. After each successful start
the daemon keeps the newest two folders in `damaged/` and any younger than
seven days, and only the newest schema-upgrade set in `backups/` (none are
removed while an upgrade is pending); older copies are removed and the log
says how many. Folders and files you put there by hand are never touched.

What you see: CLI commands report `daemon pid N exited during startup without
opening PATH`, followed by the `start:` line from the daemon log. The daemon
log (`~/.local/state/ibkr/ibkr-daemon.log`, or under `$XDG_STATE_HOME/ibkr/`)
ends with a `start:` line naming the failed check and this section.

Where things are, under `$XDG_STATE_HOME/ibkr/` (default `~/.local/state/ibkr/`):
`daemon.db` and its WAL files, the `daemon.db.head` watermark, the
`order-preview-key-v2` signer key, verified backups in `backups/` (each
`<label>.db` with `.target.db` and `.maintenance.json` from a schema upgrade),
and sealed pre-cutover artifacts in `legacy-sealed/<cutover-id>/`.

Steps:

1. Leave the daemon stopped. For an urgent cancel or exit, use TWS or IB
   Gateway directly.
2. Read the failed check:
   `grep 'start:' ~/.local/state/ibkr/ibkr-daemon.log | tail -n 3`
3. Preserve the evidence before touching anything. Copy only the live store
   and its logs; `backups/`, `damaged/` and `statements/` stay where they are
   and are not changed by recovery:
   `d=~/.local/state/ibkr.failed-$(date +%Y%m%d-%H%M); mkdir -p "$d" && cp -p ~/.local/state/ibkr/daemon.db{,-wal,-shm,.head} ~/.local/state/ibkr/*.log ~/.local/state/ibkr/order-preview-key-v2 "$d"/`
   A missing `daemon.db-shm` is normal. Remove the copy once the incident is
   closed; it is as large as `daemon.db`.
4. List the recovery material:
   `ls -la ~/.local/state/ibkr ~/.local/state/ibkr/backups ~/.local/state/ibkr/legacy-sealed`
5. If the check names a transient cause (a full disk, wrong file permissions,
   another process holding the lock), fix that cause and run `canary restart`.
6. If the check says that both records of the authority watermark are
   unreadable, or that the watermark is invalid or cannot be decoded, follow the
   next section.
7. Otherwise restoring is a deliberate offline decision, not a routine step: a
   backup is older than the watermark, which refuses it by design, and the
   preview signer, broker open orders and order-ID floors must agree with the
   restored head before writes resume. Canary has no restore command; keep
   the preserved copy and reconcile against the broker before replacing
   anything.

### Replace an unreadable `daemon.db.head`

The file is there, but holds no record that can be trusted. The database may be sound, but nothing proves that it holds the
newest commit, and an older one could have forgotten an order that was sent.
Settle that yourself, with the daemon stopped and the copy from step 3 above in
`$d`:

1. Write down what the database itself says:
   `sqlite3 -readonly "$d/daemon.db" "SELECT json_object('version',1,'head',json_object('AuthorityEpoch',authority_epoch,'HeadGeneration',head_generation,'LastEventSeq',last_event_seq,'SignerGeneration',signer_generation)) FROM store_meta" > "$d/head.new"; cat "$d/head.new"`
2. Look at what is left of the damaged file:
   `LC_ALL=C tr -cd '[:graph:]' < "$d/daemon.db.head"; echo`
   If a `HeadGeneration` you can still read there is higher than the one in
   step 1, stop: the database is older than its watermark, and the last step of
   the list above applies.
3. Compare the newest order events with the orders and trades in TWS or IB
   Gateway:
   `sqlite3 -readonly "$d/daemon.db" "SELECT e.occurred_at, o.type, o.order_ref, o.reserved_order_id, o.status FROM order_events o JOIN event_log e USING (event_seq) ORDER BY event_seq DESC LIMIT 30"`
   If the broker has an order from Canary that the database lacks, stop, as in
   step 2. Times are in UTC.
4. Only when both agree, accept the database as it is:
   `install -m 600 "$d/head.new" ~/.local/state/ibkr/daemon.db.head`, then
   `canary restart`.

## Current limits

A change in these areas should close the gap, not build on it.

| Area | Limit today |
|---|---|
| Backup and restore | The code creates and verifies a standalone backup, and upgrades use it. There is no scheduled backup, restore command, retention policy or off-host copy. |
| Observation pagination | Results order by observation time and ID while the cursor carries only the ID. General research queries wait on a corrected cursor. |
| Read concurrency | One connection serves reads and broker-critical writes, and several history readers scan broadly. |
| Integrity coverage | Event headers, observation metadata, typed projections, broker bindings and current statement rows are not covered by one whole-record digest. |
| Migration layout | Append-only triggers are attached to migration 1. A new trigger belongs in the migration that creates its table, so old checksums stay fixed. |

[Architecture](architecture.md) says which process owns which state, and
[Trading Policy](../understand/policy.md) covers the limits a person writes.
