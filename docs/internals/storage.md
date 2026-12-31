# Storage

Updated: 2026-12-30 08:51 CET

`canary daemon` persists runtime state, evidence, consumed preview tokens and
broker order-ID floors in one local SQLite file (`daemon.db`, pure-Go driver in
`internal/daemon/corestore`). Only the daemon writes `daemon.db`; other
processes query typed daemon RPCs, while policy TOMLs, immutable Interactive
Brokers (IBKR) Flex XMLs (`statements/flex-*.xml`), `order-preview-key-v2`, app
state and recovery folders stay outside the database
([Architecture](architecture.md)). A sibling lock file prevents a second daemon
on another `CANARY_SOCKET` from opening the same `daemon.db`
([isolated stacks](architecture.md#running-more-than-one-instance)).

[![What the daemon storage layer owns and what remains outside it](../../site/diagrams/storage-overview.svg)](../../site/diagrams/storage-overview.svg)

## The data model

[![Physical entity relationships in daemon.db schema version 14](../../site/diagrams/sqlite-data-model.svg)](../../site/diagrams/sqlite-data-model.svg)

Schema version 14 (`internal/daemon/corestore/schema.go`; diagram builds fail
on drift; solid lines are SQLite foreign keys, dashed lines Go invariants):

| Role | Tables | Row contract |
|---|---|---|
| Current state | `state_documents`, `statement_files`, `statement_equity_days`, `statement_records`, `statement_metadata` | Latest accepted JSON snapshot or selected statement row per scope (`scope_key` binds Flex query generation). |
| Decision & event log | `event_log` (+ projections `regime_decisions`, `rule_transitions`, `stress_transitions`, `capital_events`, `risk_policy_events`, `proposal_outcomes`, `order_events`) | Immutable JSON event and digest (never rewritten across schema versions; closed-order broker status repeats thin after 7 days to first, last and 1/day). |
| Measurements | `observations`, `earnings_events` | Provenance-stamped source observations (`decision_eligible` flag) and per-provider earnings dates. |
| Irreversible safety state | `broker_scopes`, `consumed_preview_tokens`, `order_id_floors`, `order_events` | Relational columns with append-only triggers preventing token replay or order-ID rollback. |
| Statement versions | `statement_*_versions` | Stored on first sight and on broker restatements (unchanged refetches deduplicate). |

## Commits, transmissions and reads

State mutations commit `state_documents` plus the `observations`/`event_log`
row and advance the write counter in one SQLite transaction. They then
overwrite and `fsync` the older slot of the dual-record checksummed
`daemon.db.head` file before publishing to memory/RPC (v5.1.2 and earlier read
only the `head` field and rewrite a single record that v5.2+ upgrades back to
dual-record). If the
`daemon.db.head` write fails, the store latches unhealthy and blocks further
writes until a writer-locked background integrity check re-verifies schema,
foreign keys and digests (I/O, full-disk, corruption and rollback faults stay
blocked until restart/recovery).

### Protect a broker transmission

Before any order byte hits the socket, one SQLite transaction binds the broker
route, marks the preview token spent, advances `order_id_floors` and appends
the pre-transmit `order_events` record; transaction failure aborts the send.

Read current state and history (`canary rules history`, `canary recon equity`,
`canary orders open|history`, `canary order status`, `canary edge`) only via
daemon RPCs. Never open a live `daemon.db` with `sqlite3` or external tools
(which fail with `database is locked` or trigger `outside_opener`).

## Durability, startup gate and upgrades

- Runtime locking: write-ahead log (WAL) mode, foreign keys, `synchronous=FULL`,
  one serialised connection (every production query must be indexed and
  bounded), and an exclusive SQLite lock with an in-memory WAL index (no
  `daemon.db-shm`). Presence of `-shm` at startup halts, and a 1-second
  watchdog latches `outside_opener` and snapshots
  `damaged/outside-opener-<time>/` if `-shm` appears or WAL is swapped mid-run. Auto-checkpoints at 8,000 pages (~33 MB,
  `journal_size_limit` 64 MiB) and folds into the database on orderly stop.
- Startup gate: before opening the RPC socket or broker link, Canary verifies
  permissions, application ID, schema version, checksummed migrations,
  table/index/trigger inventory, `quick_check`, foreign keys, `daemon.db.head`
  and payload digests. Future-dated cached FX, borrow fees, short-sale/halt
  lists and automated earnings drop and refetch on backward clock jumps (regime
  daily series refetch with fallback), whereas future-dated terminal-reviewed
  earnings halt startup until the OS clock is fixed. Unreadable Flex XMLs are
  flagged in `canary status` without halting startup.
- Schema upgrades & `lost_write`: older schemas are backed up at current head,
  migrated on a sibling candidate file (tracked by an fsynced phase manifest),
  validated and published atomically (newer schemas are refused). Missing
  commits latch `daemon_storage_unavailable` (`lost_write`), keeping reads up,
  blocking writes and copying database, WAL and head to
  `damaged/lost-write-<time>/` (inspect copies only with
  `sqlite3 "file:daemon.db?immutable=1"` so WAL is not folded, then run
  `canary restart`).

### Recover from a failed startup check

Startup halts (`start:` in `~/.local/state/ibkr/ibkr-daemon.log`) whenever
`daemon.db`, `daemon.db.head` or `order-preview-key-v2` fails verification so
order-safety state never rolls back. On page/content corruption, Canary
snapshots `damaged/` and auto-rebuilds row-by-row only if every row copies
(apart from refetchable calendar/chart/regime/gamma/halt caches), full
integrity/hash checks pass, and write head `>= daemon.db.head` (retaining the 2
newest `damaged/` snapshots plus any `< 7d`, and the newest `backups/` upgrade
set). Otherwise recover manually:

1. Leave the daemon stopped; manage urgent orders directly in Trader
   Workstation (TWS) or IB Gateway.
2. Read the failure reason:
   `grep 'start:' ~/.local/state/ibkr/ibkr-daemon.log | tail -n 3`
3. Preserve live files before touching anything (`daemon.db-shm` may be absent;
   delete `$d` after closing the incident):
   `d=~/.local/state/ibkr.failed-$(date +%Y%m%d-%H%M); mkdir -p "$d" && cp -p ~/.local/state/ibkr/daemon.db{,-wal,-shm,.head} ~/.local/state/ibkr/*.log ~/.local/state/ibkr/order-preview-key-v2 "$d"/`
4. Inspect available recovery sets:
   `ls -la ~/.local/state/ibkr ~/.local/state/ibkr/backups ~/.local/state/ibkr/legacy-sealed`
5. If transient (full disk, permissions, stale lock holder), fix the cause and
   run `canary restart`.
6. If `daemon.db.head` has no valid record while `daemon.db` is intact, follow
   the watermark reconstruction steps below.
7. Otherwise reconcile offline against TWS/Gateway before replacing any file
   (backups predate `daemon.db.head` and cannot be swapped in without verifying
   preview signer, open orders and order-ID floors; Canary provides no blind
   restore command).

To reconstruct an unreadable `daemon.db.head` (daemon stopped, `$d` backup taken):
1. Extract the database's own metadata:
   `sqlite3 -readonly "$d/daemon.db" "SELECT json_object('version',1,'head',json_object('AuthorityEpoch',authority_epoch,'HeadGeneration',head_generation,'LastEventSeq',last_event_seq,'SignerGeneration',signer_generation)) FROM store_meta" > "$d/head.new"; cat "$d/head.new"`
2. Inspect surviving bytes in the damaged watermark:
   `LC_ALL=C tr -cd '[:graph:]' < "$d/daemon.db.head"; echo`
   Stop if any readable `HeadGeneration` exceeds step 1 (`daemon.db` rolled back).
3. Cross-check recent journalled orders (UTC) against TWS / IB Gateway:
   `sqlite3 -readonly "$d/daemon.db" "SELECT e.occurred_at, o.type, o.order_ref, o.reserved_order_id, o.status FROM order_events o JOIN event_log e USING (event_seq) ORDER BY event_seq DESC LIMIT 30"`
   Stop if the broker holds any Canary order missing from `daemon.db`.
4. Only when steps 2 and 3 agree, install the watermark and restart:
   `install -m 600 "$d/head.new" ~/.local/state/ibkr/daemon.db.head && canary restart`

## Current design limits

- Backups: verified backups run on schema upgrades only (no scheduled off-host
  backup or automated restore command).
- Pagination & concurrency: observation cursors track ID without timestamp, and
  one SQLite connection serialises history scans against broker writes.
- Digest & trigger scope: event headers, observation metadata, projections,
  broker bindings and current statement rows lack whole-row digests; new
  append-only triggers belong in the migration creating each table so prior
  migration checksums stay immutable.
