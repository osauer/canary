# Platform settings

Platform settings are the daemon's writable runtime preferences, such as the
trading freeze and the date format. This page says who owns them, who may
change which key, and what a write records.
The document, its version and its keys are `internal/daemon/settingsdoc`; the
store and the check of who may change a key are
`internal/daemon/platform_settings.go`.

## Ownership

- The preferences are one versioned compare-and-swap state document in
  `$XDG_STATE_HOME/ibkr/daemon.db`: each write names the revision it read and
  fails if the stored document has moved on since. The daemon never reads a
  `platform-settings.json` file and never falls back to one.
- The key list, the types and what each key means live in one place: the
  registry in `internal/rpc/settings.go`. The
  [configuration reference](../../docs/docs/reference/config.md) and
  `canary settings set --help` are generated from it.
- TOML, config and the build own the gateway endpoint, account, client id,
  trading enablement and trading mode. None of these is writable here.
- `trading.limits.*` is retired. The order limits are the risk constitution's
  (`risk-policy.toml`) `[order_limits]` ([risk-policy.md](risk-policy.md),
  "Order limits"). A stored override still decodes but is never read, and
  setting one is refused.
- Some things are not settings: reviewed terminal earnings evidence
  ([trading-rulebook.md](trading-rulebook.md)), the owner watchlist
  (`internal/daemon/watchlist.go`), and market-data entitlements, which are
  never stored.
- A document that carries a block newer than the decoder's version is
  refused. That way a rollback never reads a newer preference as an old one.

## Contract

Every returned field carries:

- `access`: `read` or `write`;
- `source`: `runtime`, `config`, `build`, `observed` or `policy`;
- a `reason`, for a read-only value that needs one.

`settings.update` and `PATCH /api/settings` take writes under these rules:

- Both accept only writable fields. Unknown fields and writes to read-only
  fields return 400.
- `null` clears an override.
- `PATCH /api/settings` refuses any `trading` key. Those are CLI only.

The daemon judges each key of a patch by the key's class and the write's
origin (the label that says who asked, see
[agent-origin-gating.md](agent-origin-gating.md)), and denies by default
([strategy-register.md](strategy-register.md), "Settings: classes the daemon
enforces"). One refused key refuses the whole patch.

| Class | Keys | Origins accepted |
|---|---|---|
| `safety` | `trading.freeze`, `trading.tws_order_control.enabled` | `human-tty` |
| `owner` | `features.*`, `chains.recorder.enabled`, `regime.journal.enabled`, `stress.journal.enabled`, `display.date_format`, `cash_sweep.currency_priority` | `human-tty`, `human-paired-device` |
| `collection` | `chains.recorder.symbols` | any |

- The CLI marks a write as `agent` when it comes from an agent session or from
  a stdin that is not a terminal. So an agent can change collection keys only.
  The Codex rules (the command rules agents run under in Codex) refuse every
  settings write.
- An accepted change commits the document and its `platform_settings_update`
  audit event in one transaction, before the new view is published. A no-op
  advances nothing. A conflict or database error rolls back both.
- Only the two safety keys bear on broker writes. No owner or collection key
  can enable one.
- `trading.freeze = true` blocks every new broker write. The freeze does not
  block a cancel, but any other blocker still refuses it.
- Changing either safety key is terminal-only in disabled, paper and live
  modes.
- A standing-purpose setting grants no order authority. It bypasses no fresh
  exact-contract or risk evidence.
- `trading.tws_order_control.enabled` is off by default, and a change advances
  the trading-control generation. Beside it sits `paper_proven_at`, which only
  the daemon writes. The live account stays off until `paper_proven_at` exists
  ([tws-order-control.md](tws-order-control.md)).
- `settings.get` and `settings.update` work without a gateway connection.
- MCP `canary_settings` is read-only, and no MCP tool writes a platform
  setting.
- The SPA (Canary's web app) honours `access` before it enables a control.
- The order staging switch is not a platform setting. It lives in the staging
  state document, with the staged orders and the account staging is tied to.
  It is on by default. `staging.set` switches it from any origin, through
  `canary staging on|off` or the MCP tool `canary_staging`
  ([order-staging.md](order-staging.md)). The switch carries no limit: the
  staging caps are `[order_limits]` keys.

## Cash sweep ordering

`cash_sweep.currency_priority` changes only the final ordering of currencies.
It never:

- writes `protection.toml`;
- opts into the reserve design;
- changes a cushion, floor, cap or funding check;
- authorises an FX conversion.

`settings.cash_sweep.get` and `settings.cash_sweep.set_priority` are in no
catalogue: no MCP tool, CLI command or agent grant offers them. They sit
outside the class gate above. A save through them needs `currency_priority`,
`expected_revision` and an immutable `request_id`. It is not judged by origin,
and it is always audited as agent origin. Through `settings.update`, the same
key is `owner` class.

Retrying a request id returns its saved revision and the current settings. It
never applies the choice again. An id reused with other terms is refused.

## Cash policy settings

`policy.cash.get`, `policy.cash.check` and `policy.cash.apply` let the
Settings screen of Desk (the owner's separate console) edit three things: the
protection policy's `[cash.leveling]` and `[cash.sweep]` keys, and the risk
constitution's `[order_limits]`. They are in no catalogue: not MCP, not the
CLI, not an agent grant.

- Check validates a draft and writes nothing. Apply takes the checked terms
  and a confirmation reference.
- A cap change needs the owner's confirmation on the device. Canary verifies
  it itself, against the constitution's `[desk_device]`. Otherwise the save
  fails with `confirmation_unverifiable`.
- A reference may rely on an earlier save (`confirmed_by`) only when all of
  these hold:
  - the new save has no consequence at the broker;
  - the earlier save was confirmed by the same credential the reference
    names;
  - the earlier save was itself freshly confirmed on the device, never
    through a chain of reliances;
  - the new save comes inside `[cash] confirmation_window`.

  A window of `"0s"` refuses every reliance.
- The constitution is written first. A failure after that is reported
  `partial`.
- A request id reused with other terms fails with `request_reused`.

Presets and the rules for order caps are in [risk-policy.md](risk-policy.md),
"Presets and Desk's order-cap saves".

When changing this surface, change the daemon's permissions and tests first,
then the adapters, then the docs.
