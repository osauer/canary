# Strategy register

The register is the one list of machine strategies in the risk policy. Each
entry is written by the owner and names a compiled rule, the lab spec it
implements, its sleeve, its risk allocation and its stage. Read this before
changing `internal/register`, `internal/risk/register.go` or the settings
classes.

State, checked against the code 2026-12-06 10:07 CET: built; both compiled rules
send rows. No agent writes an entry, a promotion or a stage.

## Decision

Owner, 2026-10-18 09:01 CEST: "Accept the four review fixes: one register for
all machine strategies, the ladder stage in Canary's risk policy, shadow on the
production path, and strategies declaring the data Canary collects."

No machine strategy adds risk, or reserves risk budget, without an entry the
owner wrote. Owner, 2026-10-18 21:05 CEST: "we NEVER want shadow". Shadow is the
state of an entry not yet written live, never a required step.

## 1. The register

`[mandate.core]` is the first entry (id and sleeve `core`) and keeps its own
table, so the owner's file and fingerprint stay as written. Every other strategy
is a `[mandate.strategies.<id>]` table. Code reads one list,
`ConstitutionMandate.Register()`, resolved per verdict by `register.Resolve`.

| Key | `[mandate.core]` | `[mandate.strategies.<id>]` |
|---|---|---|
| `rule` | required | required |
| `spec_hash` | required to go live | required |
| sleeve | `core` | `sleeve`: unique, never `owner`, `rule` or `core` |
| allocation | `[mandate.sleeves] core_vol_pct` | `risk_allocation_pct`; overlay: `overlay_vol_pct` |
| `stage` | absent reads `shadow` | `shadow`, `live` or `suspended` |
| `scale_pct` | 25, 50 or 100 once `stage` is written | 25, 50 or 100 |

- **Refuses the file** (the last good policy stays): an unknown key or a value
  out of range, `[mandate.strategies.core]`, two entries on one sleeve, rule or
  fund line, machine allocations above `vol_target_pct`, a live entry on a rule
  this build serves no rows for, a live `kill_drawdown_k` of 1 or more.
- **Holds that strategy only**, named: a required key unwritten, a rule not
  compiled in, a `spec_hash` that is not the compiled rule's, a rule written in
  the other table form, a `signal` not in the library. It serves no rows and no
  shadow record, and its verdict reads hold.
- **Daemon holds** leave the entry live: a data hold, the kill rule past its
  bound, `kill_drawdown_k` unwritten. Buys stop; only the sale to zero the
  frozen month wants is served, for the owner's review (`core.owner_review`).

### The compiled rule catalogue

`internal/register` carries `core-ibcf-v1` (bucket `core_rebalance`) and the
parameterised `timed-holding-v1` (bucket `strategy_rebalance`). Neither bucket
is pre-authorisable. The loader allows one entry per rule, so one
`timed-holding-v1` entry at a time.

A spec hash names a spec, not its code. So a compiled rule's parity fixture is
pinned to its rule and hash in a test: a behaviour change under the same hash
fails parity. A parameterised rule carries no hash; the entry's `spec_hash` is
the owner's citation (`strategy-evaluator.md` §4).

## 2. Stages and the risk allocation

| Effective stage | Serves | Reserves |
|---|---|---|
| shadow | the verdict; the shadow record | nothing |
| live | the verdict and its rows | scale / 100 × its allocation |
| suspended | its state | nothing |
| live with an entry hold | its hold | its reservation while it holds positions |

A reservation moves only with the owner's written stage, scale or removal, never
with data. An entry hold (a key, a build that no longer carries the rule)
keeps the reservation while the sleeve holds positions; otherwise a new build
would drop it and the next breach would cut the holding first. A flat sleeve
on an entry hold reserves nothing.

### Rows for every live entry

Each live entry's month is served as the core's is (`core-sleeve.md`, "Phase 2
as built"): one `strategy_rebalance` row, episode
`strategy:<id>:<account>:<mode>:<YYYY-MM>`, never pre-authorisable, never queued
to the open. Placement is in `mandate-risk-budget.md`, "Placement".

Phase 3 (Option B) binds the arming to a digest of every entry's keys and the
core's and overlay's allocations. An edit of any of them withdraws the standing
mandate for strategy buys until the owner confirms again (`deskRegisterDigest`).
Sales, reductions and protection still go, except a row served for the owner's
review, which the standing mandate never sends (owner, 2026-10-19).

## 3. Shadow on the production path

- Shadow runs the strategy's own verdict code on a paper position that moves
  only by the record's simulated fills, on a hypothetical book in which the
  strategy's real units are replaced by the paper position.
- The hypothetical verdict is never kept, served or counted in the forced
  reduction's streak. Nothing is reserved.
- The record is append-only in `daemon.db`, scope `shadow/<id>`, kinds
  `decision`, `hold`, `intent`, `fill`, with unique keys so a retry never
  doubles the position. Only an entry in effective stage shadow writes it; a
  live entry keeps none. A fill is the whole quantity at the session's close;
  a missing close leaves it pending.
- No order path reads the shadow scope (a test scans for it), and shadow
  produces no proposal row.
- A shadow fill is not evidence of the live fill rate.
- Not built: the record kind `controller` for Desk's would-send decisions.

## 4. Strategies declare their data

- Each compiled rule declares the series and option chains it reads. The
  recorder reads US chains only. The core declares its fund's series, a
  `timed-holding-v1` entry its fund's and its signal line's; no rule in the
  catalogue declares a chain.
- Canary collects what holdings and every entry with a compiled rule declare,
  in any stage, plus the research list. Collection needs no live entry: a
  chain's past can never be recorded later.
- A strategy's series rides its own loop after the verdict, under
  `strategy:<id>:con:<contract id>`, so it never ages the verdict.
- Chain priority inside the recorder's limits: held underlyings, live
  strategies, then shadow, suspended and held ones, the research list. The
  rest is recorded `skipped_symbol_cap`.
- `chains.recorder.enabled` is the owner's off switch: unset, the recorder runs.

### Settings: classes the daemon enforces

Every settings key has one class (`rpc.SettingsKeys`). The daemon decides by the
write's origin and denies by default.

| Class | Keys | Who may write |
|---|---|---|
| `safety` | `trading.freeze`, `trading.tws_order_control.enabled` | a human terminal only |
| `owner` | the protection control, the collection off switches, every preference | a human terminal or the owner's paired device |
| `collection` | `chains.recorder.symbols` | any origin; market-data reads only |

The hook (`claude-plugin/hooks/canary-pre-tool-use.sh`) carries a copy of the collection
list, and Claude Code leaves settings writes to it; `.codex/rules/canary.rules`
refuses every settings write. The daemon is the guard either way. Data
purchases are not settings and stay the owner's.

## 5. Desk's entry rules and the scorecard

- A `strategy_rebalance` fill scores in its entry's sleeve, a `core_rebalance`
  fill in the core's.
- An entry-rule template's fills count as the owner's until the rule is
  registered with its own entry, sleeve and allocation. Today
  `desk.execution.submit` refuses an entry-rule addition (`intent_not_served`).
  Before one is served, the resolver must count it as the owner's, with a test.
- Open: the scorecard resolver tags a fill `rule` when its journal transmit
  origin is the daemon's. Whether an owner fill can carry that origin was not
  established; it needs a round-trip test before any classification changes.
  The intended fix is to classify by the order's staged attempt.
- Open: whether a hand trade of the core's fund scores as the owner's or the
  core's.

## 6. Authority and evidence

Entries live in `risk-policy.toml`; compiled rules in the binary; the effective
stage in each mandate verdict; the shadow record in `daemon.db`. `canary
mandate` lists the register.

## 7. Exceptions and change control

- Only the owner changes an entry, with a higher `policy_version` and the
  instruction and time recorded in the file.
- A promotion cites the lab's verdict in its comment. The code checks the hash,
  not the verdict.
- `stage = "suspended"` stops a strategy and releases its reservation; its
  positions stay in its sleeve until sold.
- No entry admits an order the mandate gate refuses.
