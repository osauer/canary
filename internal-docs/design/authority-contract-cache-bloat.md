# Contract-cache bloat in the daemon authority

Record of a fixed defect and the prohibitions that came out of it. Read before
adding a writer to the observation ledger or touching startup verification.
State: every part is built (checked 2026-12-06 09:56 CET); written 2026-07-31.

## What happened

The daemon appended its whole IBKR contract cache to the append-only
observation ledger every 60 seconds. Nothing read those rows. By 2026-07-31
they were 5.1 GB of a 5,991 MiB `daemon.db`. The daemon verifies the whole
file before it opens its socket, so each restart waited about 47 seconds.

The contract cache is derived data: IBKR re-serves it on request and no
decision rests on it. It does not belong in the ledger.

## What was built

- The cache is saved as current state only; no observation is appended
  (`SaveContractCache`, `internal/daemon/market_observation_store.go`).
- Migration 4 deleted the existing rows under a destructive approval
  (`contractCacheObservationPrune`, `internal/daemon/corestore/schema.go`).
- The out-of-place upgrade compacts its candidate with `VACUUM INTO`
  (`internal/daemon/corestore/upgrade.go`).
- The post-migration integrity pass runs only when a migration applied
  (`internal/daemon/corestore/store.go`).
- The socket wait follows the authority file's size (`dial.StartupBudget`).

## What must not be done

- Do not add general retention or expiry to the observation ledger. It is the
  audit record; how far back the desk can prove its decisions is the owner's
  policy decision, not a disk-space fix.
- Do not weaken the startup integrity check (`quick_check`,
  `foreign_key_check`, `checkApplicationHashes`). It was slow because the file
  was too large.
- Do not drop the `observations_no_delete` trigger outside a migration.
  `corestore.Open` validates the live schema against the migration manifest
  and refuses a hand-altered database.
- Delete ledger rows only through a migration whose `destructiveApproval`
  names the exact statements and the reason.
