# Strategy register

The register is the risk policy's one list of machine strategies: the
strategies run by a compiled rule, as opposed to what the owner trades by
hand. The owner writes every entry. An entry names a compiled rule, the lab
spec that rule implements, the strategy's sleeve (its part of the book for
risk accounting), its risk allocation and its stage: `shadow`, `live` or
`suspended` (section 2).

Both rules in the catalogue (below) serve proposal rows, the order
proposals the owner confirms or Desk sends. Strategy one's screen,
`strong-names-v1`, is not in the catalogue and sends nothing
([strategy-evaluator.md](strategy-evaluator.md) §11). No agent writes an entry, a promotion or a stage.

The code is in `internal/register` and `internal/risk/register.go`. This page
also covers the settings classes the daemon enforces.

## Decision

All machine strategies share one register. A strategy's stage on the ladder
from shadow to live lives in Canary's risk policy. Shadow, which places no
order, runs on the same production code as live (section 3). Each strategy
declares the market data it reads, and Canary collects it (section 4).

No machine strategy adds risk, or reserves risk budget, without an entry the
owner wrote. Shadow is the state of an entry the owner has not yet written
live. It is never a required step.

## 1. The register

`[mandate.core]` is the first entry. Its id and its sleeve are both `core`. It
keeps its own table, so the owner's file and fingerprint stay as written. Every
other strategy is a `[mandate.strategies.<id>]` table. Code reads all of them as
one list, `ConstitutionMandate.Register()`, which `register.Resolve` resolves
for each verdict.

| Key | `[mandate.core]` | `[mandate.strategies.<id>]` |
|---|---|---|
| `rule` | required | required |
| `spec_hash` | required to go live | required |
| sleeve | `core` | `sleeve`: unique, never `owner`, `rule` or `core` |
| allocation | `[mandate.sleeves] core_vol_pct` | `risk_allocation_pct`; overlay: `overlay_vol_pct` |
| `stage` | absent reads `shadow` | `shadow`, `live` or `suspended` |
| `scale_pct` | 25, 50 or 100 once `stage` is written | 25, 50 or 100 |

**The file is refused**, and the last good policy stays, for:

- an unknown key, or a value out of range;
- a `[mandate.strategies.core]` table;
- two entries on one sleeve, one rule or one fund line;
- machine allocations above `vol_target_pct`;
- a live entry on a rule this build serves no rows for;
- a live `kill_drawdown_k` of 1 or more.

**Only that strategy holds**, and the hold names it, for:

- a required key left unwritten;
- a rule that is not compiled in;
- a `spec_hash` that is not the compiled rule's;
- a rule written in the other table form;
- a `signal` that is not in the library.

A strategy held this way serves no rows and no shadow record, and its verdict
reads hold.

**The daemon holds, and the entry stays live**, for:

- a data hold;
- the kill rule (the lab spec's drawdown test, `strategy-evaluator.md` §3)
  past its bound;
- `kill_drawdown_k` unwritten.

Under a daemon hold, buys stop. Only the sale to zero that the frozen month
wants is served, and it is served for the owner's review (`core.owner_review`).
The frozen month is the month's target, frozen once after the decision day's
close (`core-sleeve.md`, "Decision, trend and size").

### The compiled rule catalogue

`internal/register` carries two rules:

- `core-ibcf-v1`, in bucket `core_rebalance`;
- `timed-holding-v1`, a parameterised rule, in bucket `strategy_rebalance`.

A bucket is the kind of proposal row a rule serves. Neither bucket is
pre-authorisable: neither can join the
[pre-authorised buckets](../../docs/docs/understand/glossary.md) whose rows
Canary places by itself. The loader allows one entry per rule, so there is one
`timed-holding-v1` entry at a time.

A spec hash identifies the written spec, not the code that implements it. So a
test pins each compiled rule's parity fixture (the lab's synthetic fixture,
`strategy-evaluator.md` §4) to the rule and its hash. A behaviour change under
the same hash then fails parity. A parameterised rule carries no hash. For it,
the entry's `spec_hash` is the owner's citation (`strategy-evaluator.md` §4).

## 2. Stages and the risk allocation

An entry's effective stage decides what it serves and what it reserves of its
risk allocation.

| Effective stage | Serves | Reserves |
|---|---|---|
| shadow | the verdict; the shadow record | nothing |
| live | the verdict and its rows | scale / 100 × its allocation |
| suspended | its state | nothing |
| live with an entry hold | its hold | its reservation while it holds positions |

A reservation moves only when the owner writes a stage, a scale or a removal.
It never moves with data. An entry hold (a key, or a build that no longer
carries the rule) keeps the reservation while the sleeve holds positions.
Otherwise a new build would drop the reservation, and the next breach would cut
the holding first. A flat sleeve on an entry hold reserves nothing.

### Rows for every live entry

Each live entry's month is served the way the core's is (`core-sleeve.md`,
"Phase 2 as built"). That is one `strategy_rebalance` row, with the episode
`strategy:<id>:<account>:<mode>:<YYYY-MM>`. The row is never pre-authorisable
and never queued to the open. Placement is described in
`mandate-risk-budget.md`, "Placement".

In Phase 3, option B, Desk's controller sends these rows under the standing
mandate, which the owner arms on a paired device (`core-sleeve.md`, "Phase 3
as built"). Phase 3 binds the arming to a digest of every entry's keys and of
the core's and overlay's allocations. An edit to any of them withdraws the
standing mandate for strategy buys until the owner confirms again
(`deskRegisterDigest`). Sales, reductions and protection still go. The
exception is a row served for the owner's review, which the standing mandate
never sends.

## 3. Shadow on the production path

- Shadow runs the strategy's own verdict code on a paper position. The paper
  position moves only by the record's simulated fills. The verdict is taken on
  a hypothetical book, in which the paper position replaces the strategy's real
  units.
- The hypothetical verdict is never kept, never served and never counted in the
  forced reduction's streak. Nothing is reserved.
- The shadow record is append-only, in `daemon.db` under scope `shadow/<id>`.
  Its kinds are `decision`, `hold`, `intent` and `fill`. Their keys are unique,
  so a retry never doubles the position.
- Only an entry in effective stage shadow writes the record. A live entry keeps
  none.
- A fill is the whole quantity at the session's close. A missing close leaves
  the fill pending.
- No order path reads the shadow scope, and a test scans for it. Shadow
  produces no proposal row.
- A shadow fill is not evidence of the live fill rate.
- Not built: the record kind `controller`, for Desk's would-send decisions.

## 4. Strategies declare their data

- Each compiled rule declares the series and option chains it reads. The
  recorder reads US chains only.
- The core declares its fund's series. A `timed-holding-v1` entry declares its
  fund's series and its signal line's. No rule in the catalogue declares a
  chain.
- Canary collects what holdings declare and what every entry with a compiled
  rule declares, in any stage, plus the research list. Collection needs no live
  entry, because a chain's past can never be recorded later.
- A strategy's series is read after the book's mandate verdict and stored
  under its own key, `strategy:<id>:con:<contract id>`. So reading it never
  delays the verdict, and the series never enters it.
- Inside the recorder's limits, chains go in this order: held underlyings; live
  strategies; then shadow, suspended and held ones; then the research list. The
  rest is recorded as `skipped_symbol_cap`.
- `chains.recorder.enabled` is the owner's off switch. While it is unset, the
  recorder runs.

### Settings: classes the daemon enforces

Every settings key has one class (`rpc.SettingsKeys`). The daemon judges each
write by its origin, and it denies by default.

| Class | Keys | Who may write |
|---|---|---|
| `safety` | `trading.freeze`, `trading.tws_order_control.enabled` | a human terminal only |
| `owner` | the protection control, the collection off switches, every preference | a human terminal or the owner's paired device |
| `collection` | `chains.recorder.symbols` | any origin; market-data reads only |

The Claude Code hook (`claude-plugin/hooks/canary-pre-tool-use.sh`) delegates to
`canary internal-hook pre-tool-use` (`internal/agentguard`), which reads the
collection keys from `rpc.SettingsKeys()`, and Claude Code leaves settings
writes to it. The hook passes a settings write only when every key it sets is
in the `collection` class.
`.codex/rules/canary.rules` refuses every settings write. Either way, the daemon
is the guard. Data purchases are not settings, and they stay the owner's.

## 5. Desk's entry rules and the scorecard

- A `strategy_rebalance` fill scores in its entry's sleeve. A `core_rebalance`
  fill scores in the core's.
- An entry-rule template's fills count as the owner's until the rule is
  registered with its own entry, sleeve and allocation. Today
  `desk.execution.submit` refuses an entry-rule addition (`intent_not_served`).
  Before one is served, the resolver must count it as the owner's, and a test
  must show that.
- Open: the scorecard resolver tags a fill `rule` when its journal's transmit
  origin is the daemon's. It is not established whether an owner fill can
  carry that origin. A round-trip test is needed before any classification
  changes. The intended fix is to classify by the order's staged attempt:
  the attempt the order journal records before the first frame reaches the
  broker (not TWS order staging).
- Open: whether a hand trade of the core's fund scores as the owner's or as the
  core's.

## 6. Authority and evidence

| What | Where it lives |
|---|---|
| Entries | `risk-policy.toml` |
| Compiled rules | the binary |
| Effective stage | each mandate verdict |
| Shadow record | `daemon.db` |

`canary mandate` lists the register.

## 7. Exceptions and change control

- Only the owner changes an entry. The change carries a higher
  `policy_version`, and the file records the instruction and its time.
- A promotion cites the lab's verdict in its comment. The code checks the hash,
  not the verdict.
- `stage = "suspended"` stops a strategy and releases its reservation. Its
  positions stay in its sleeve until they are sold.
- No entry admits an order the mandate gate refuses.
