# Platform settings

The daemon's writable runtime preferences: who owns them, who may change which
key, and what a write records. Read before changing a settings, config or
state surface. State: document version 6 (`platformSettingsDocVersion`,
`internal/daemon/platform_settings.go`), checked 2026-12-06 09:56 CET.

## Ownership

- The preferences are one versioned compare-and-swap state document in
  `$XDG_STATE_HOME/ibkr/daemon.db`. The daemon never reads or falls back to a
  `platform-settings.json` file.
- The key list, types and per-key meaning live once, in the registry in
  `internal/rpc/settings.go`. The
  [configuration reference](../../docs/docs/reference/config.md) and
  `canary settings set --help` are generated from it.
- TOML, config and the build own the gateway endpoint, account, client id,
  trading enablement and trading mode. None is writable here.
- `trading.limits.*` is retired (owner decision 2026-10-05): the order limits
  are the risk constitution's `[order_limits]`
  ([risk-policy.md](risk-policy.md), "Order limits"). A stored override still
  decodes and is never read; setting one is refused.
- Not settings: reviewed terminal earnings evidence
  ([trading-rulebook.md](trading-rulebook.md)), the owner
  [watchlist](watchlist.md), and market-data entitlements (never stored).
- A document that carries a block newer than the decoder's version is refused,
  so a rollback never reads a newer preference as an old one.

## Contract

- Every returned field carries `access` (`read` or `write`), `source`
  (`runtime`, `config`, `build`, `observed`, `policy`) and a `reason` for a read-only
  value that needs one.
- `settings.update` and `PATCH /api/settings` accept only writable fields.
  Unknown fields and read-only writes return 400. `null` clears an override.
  `PATCH /api/settings` refuses any `trading` key: those are CLI only.
- The daemon judges each key of a patch by its class and the write's origin,
  deny by default (2026-10-18; [strategy-register.md](strategy-register.md),
  "Settings: classes the daemon enforces"). One refused key refuses the patch.

| Class | Keys | Origins accepted |
|---|---|---|
| `safety` | `trading.freeze`, `trading.tws_order_control.enabled` | `human-tty` |
| `owner` | `features.*`, `chains.recorder.enabled`, `regime.journal.enabled`, `stress.journal.enabled`, `display.date_format`, `cash_sweep.currency_priority` | `human-tty`, `human-paired-device` |
| `collection` | `chains.recorder.symbols` | any |

- The CLI marks a write from an agent session or a non-terminal stdin as
  `agent`, so an agent can change collection keys only. The Codex rules refuse
  every settings write.
- An accepted change commits the document and its `platform_settings_update`
  audit event in one transaction before the new view is published. A no-op
  advances nothing; a conflict or database error rolls back both.
- Only the two safety keys bear on broker writes; no owner or collection key
  can enable one. `trading.freeze = true` blocks every new broker write; a
  cancel is not blocked by the freeze, though any other blocker still refuses
  it. Changing either safety key is terminal-only in disabled, paper and live
  modes.
- A standing-purpose setting grants no order authority and bypasses no fresh
  exact-contract or risk evidence.
- `trading.tws_order_control.enabled` is off by default and a change advances
  the trading-control generation. `paper_proven_at` beside it is the daemon's
  to write; the live account stays off until it exists
  ([tws-order-control.md](tws-order-control.md)).
- `settings.get` and `settings.update` work without gateway connectivity. MCP
  `canary_settings` is read-only; no MCP tool writes a platform setting. The
  SPA honours `access` before enabling a control.
- The order staging switch is not a platform setting. It lives in the
  staging state document with the staged orders and the account staging is
  tied to, is on by default, and is switched by `staging.set` from any
  origin: `canary staging on|off` or the MCP tool `canary_staging` (owner
  instruction 2026-12-15 09:39 CET; [order-staging.md](order-staging.md)).
  It carries no limit: the staging caps are `[order_limits]` keys.

## Cash sweep ordering

`cash_sweep.currency_priority` changes only the final currency ordering. It
never writes `protection.toml`, opts into the reserve design, changes a
cushion, floor, cap or funding check, or authorises an FX conversion.

`settings.cash_sweep.get` and `settings.cash_sweep.set_priority` are in no
catalogue and sit outside the class gate above: a save needs
`currency_priority`, `expected_revision` and an immutable `request_id`, is not
judged by origin, and is always audited as agent origin. Through
`settings.update` the same key is `owner` class. Retrying an id returns its
saved revision and the current settings and never reapplies the choice; an id
reused with other terms is refused.

## Cash policy settings

`policy.cash.get`, `policy.cash.check` and `policy.cash.apply` let Desk's
Settings screen edit the protection policy's `[cash.leveling]` and
`[cash.sweep]` keys and, since 2026-10-07 (owner decisions 08:30 and 08:33
CEST), the risk constitution's `[order_limits]`. They are in no catalogue: not
MCP, not the CLI, not an agent grant.

- Check validates a draft and writes nothing. Apply takes the checked terms
  and a confirmation reference.
- A cap change needs the owner's device confirmation, which Canary verifies
  itself against the constitution's `[desk_device]`; otherwise the save fails
  `confirmation_unverifiable`.
- A reference may rely on an earlier save (`confirmed_by`; owner decision
  2026-10-06 15:31 CEST) only for a save with no consequence at the broker, by
  the same credential, itself freshly confirmed on the device (never a chain
  of reliances), inside `[cash] confirmation_window`. `"0s"` refuses
  every reliance.
- The constitution is written first; a later failure is reported `partial`.
  A reused request id with other terms fails `request_reused`.

Presets and order-cap rules: [risk-policy.md](risk-policy.md), "Presets and
Desk's order-cap saves".

Change the daemon's permissions and tests first, then adapters, then docs.
