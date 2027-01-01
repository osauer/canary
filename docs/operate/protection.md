# Protection and risk reduction

Updated: 2026-12-30 10:52 CET

Canary drafts close- and reduce-only proposals from live holdings, market
events and `~/.config/ibkr/policies/protection-policy.toml`
([configuration reference](../reference/config.md)). Standard builds list and
preview proposals while refusing every submit (`trading_disabled`, with no
proposal staging). Executing an order requires the [trading build](orders.md),
a fresh preview of the exact proposal revision, and either your manual
confirmation, a [pre-authorised bucket](#pre-authorised-buckets) armed on a
paired device, or a signed [queued authorisation](#queued-authorisations) (both
armed/signed via Canary Desk, a private project; open-source installs confirm
per order; Canary's automatic stop-guard maintenance below is separate).

## Commands

| Command | Broker write | Purpose |
|---|---|---|
| `canary proposals status` | no | Pre-authorised buckets, pending counts and arming state |
| `canary proposals list [--details]` | no | Current proposals (default for bare `canary proposals`), including blocked rows and reasons |
| `canary proposals refresh` | no | Recompute proposals on fresh positions and quotes |
| `canary proposals preview KEY REVISION` | no | Run Interactive Brokers (IBKR) WhatIf and mint a preview token |
| `canary proposals submit KEY REVISION` | yes | Transmit one reviewed proposal |
| `canary proposals reduce SYMBOL --percent N` | with `--submit` | Owner-sized partial close ([Reduce by a percentage](#reduce-by-a-percentage)) |
| `canary proposals request-stop SYMBOL` | no | Draft a trailing-stop proposal for an unstopped stock/ETF (clears prior `ignore`) |
| `canary proposals ignore KEY [REVISION]` | no | Suppress a proposal locally |
| `canary proposals veto KEY` | no | Cancel a pending pre-authorised send during its veto window (human only; agents refused) |
| `canary proposals queue prepare\|arm\|list\|status\|cancel` | armed window | Carry a signed proposal into the next regular open ([Queued authorisations](#queued-authorisations)) |
| `canary locks lock\|unlock\|list [SYMBOL]` | no | Exclude an underlying from bulk and automatic cuts ([Keep list](#keep-list)) |
| `canary mandate` | no | Whole-book loss measure, loss room and forced-reduction state |

## Proposals close or reduce only

Every proposal is verified twice (at proposal and preview stages) never to
open, increase or flip a position (`[authority].auto_submit` must remain
`false`). Cash sweep and currency levelling live separately under `[cash]`
([Cash management](cash.md)):

| Bucket | Proposed action |
|---|---|
| `trailing_stop` | Broker-side stock/ETF trailing stop (`DAY` by default, expiring at close without overnight gap cover, unless `[buckets.trailing_stop] tif = "GTC"`). |
| `option_loss_exit` | Full `DAY` limit exit of a standalone long option reaching the Rulebook loss threshold (not a resting stop; can stay unfilled). |
| `option_profit_trail` | `DAY` trailing limit on a standalone long option reaching `[buckets.trailing_stop.options] profit_arm_gain_pct`. |
| `option_expiry_close` | `DAY` limit close of an in-the-money standalone long option near expiry (never pre-authorised). |
| `theta_hygiene` | Close of an option whose value is predominantly extrinsic time value. |
| `risk_reduction` | Trim of an issuer from Rulebook rule 1 `act` back to `watch`, or trim of oversized index puts back to 2x the hedge band top. |
| `budget_reduction` | Trim of long option premium back within configured caps ([Budget reduction](#budget-reduction)). |
| `mandate_reduction` | Whole-book cut back within mandate loss room ([Forced reduction](#forced-reduction)). |
| `strategy_exit` | Pointer row directing multi-leg exits to `canary strategies close ID REVISION` (places nothing directly). |

Cross-bucket invariants:
- Selling puts on `hedge_symbols` indices and `risk_reduction` (Rule 1
  single-issuer concentration sales) are never pre-authorised or sent
  automatically, even under Canary Desk standing authority; both always wait
  for manual confirmation.
- Multi-leg groups (`canary strategies list`) trade only in whole units;
  single-leg proposals/reduces block with `strategy_workflow_required`
  (`canary strategies add` runs only via confirmed CLI previews).
- Standalone long calls (`default_long_calls_directional`) and non-hedge long
  puts uncovered by shares receive directional exits unless overridden per
  contract; hedge-listed index puts (`default_index_puts_protection`) receive
  none.
- Multiple buckets targeting one contract merge into a single row sized to the
  largest individual requirement (`covered_by_proposal` on the rest). Any
  resting broker order on the same contract and side blocks trims/exits
  (`existing_reduction_order`, `existing_option_exit_order`), and active
  halts/LULD pauses, stale quotes (`fresh_option_quote_required`), excess
  quantities (`quantity_outside_position`) or outdated revisions
  (`stale_revision`) hold rows blocked.

### Budget reduction

Trims non-protection long option premium (excluding `hedge_symbols` puts, puts
covering held long shares and calls covering short shares) once caps are set
(missing caps hold at `needs_your_number`; bump `policy_version` on edit):

```toml
[buckets.budget_reduction]
enabled = true
mode = "shadow"                            # "shadow" (refuses preview/submit with shadow_mode) or "active"
premium_at_risk_pct_of_risk_capital = 40
per_line_pct_of_risk_capital = 15
max_order_notional = 10000
```

Against `declared_risk_capital`, rows generate only while the drawdown brake is
engaged (set `basis = "rulebook"` without the two percentages to measure
against Rulebook net liquidation value, NLV, caps continuously). Whole-contract trims cut per-line
breaches first, then rank lines by open Rulebook breaches relieved, extrinsic
time value and unrealised loss up to `max_order_notional` per order. While the
Rulebook has no current result to rank by, for example just after a restart or
a fill, the sales the ranking chooses are held (`budget_sizing_held`): nobody
can preview or send them until the next check, and a veto window keeps running.

### Forced reduction

When `[mandate]` is configured ([Mandate](../understand/concepts.md#mandate)),
two consecutive scheduled background `reduce` verdicts 5 to 15 minutes apart
(`watching` after the first; manual `canary mandate` calls do not count) emit
`mandate_reduction` rows cutting loss measure to 95% of loss room (or down to
protected holdings when room is zero) and clearing single-name gap breaches:

- Priority order: in-the-money long options <= 3 sessions from expiry whose
  exercise would breach room, then gap-cap breaches, then cheapest loss relief
  per market value surrendered (far-OTM before longer-dated options, options
  before shares), plus a separate buy-back row for unneeded short index-hedge
  futures, each bounded by `[order_limits]`.
- Never buys back short options, never sells shares covering short options or
  needed for long-put exercise delivery, never sells protection puts or
  keep-listed names, never sells triggered by a short index hedge, and never
  cancels orders already at IBKR when a breach clears (a `within` verdict
  withdraws unsent rows; `unknown` or book changes hold them).
- Daemon-placed cuts enter between mid and bid and step to current bid after
  `[mandate.reduction] unfilled_step_after_minutes` up to `unfilled_steps`
  times (never below reviewed worst price; manually confirmed cuts never
  re-price).

## Reduce by a percentage

Preview or execute owner-sized partial closes (`--percent` `1..100`; `--plan`
scores index shock, mandate room and spread cost without minting tokens):

```sh
canary proposals reduce SYMBOL --percent 25
canary proposals reduce --portfolio --percent 25 [--plan | --mode net|longs|all]
canary proposals reduce SYMBOL --submit --preview-token TOKEN
```

`--mode net` (default) cuts net book delta, `longs` trims long-delta lines
preserving shorts/long puts, and `all` cuts every line including buying back
shorts (`--sector` and `--min-beta` filter `longs`/`all`). DAY limit orders
price within `[order_limits]` `reduce_allowance_pct` /
`reduce_option_allowance_pct` through bid/ask. `--submit --preview-token TOKEN`
(one token per leg on `--portfolio`; `--request-ref REF` deduplicates retries;
`submit_unclear` requires checking `canary orders open`; tokenless `--submit`
previews and sends in one step) transmits exact reviewed terms, re-checking
legs up to 2 minutes (`"sent_on": "recheck"`) if sibling fills shift the book,
and refusing on `token_consumed`, `position_changed`, `beyond_worst_price`,
`reduce_already_working` or any order gate.

### Index hedge

`canary proposals reduce --portfolio --mode hedge [--plan]` sizes or previews a
short Micro E-mini S&P 500 sale offsetting the mandate's index-drop shock
(rounded toward under-hedging; placed manually via `--portfolio --submit --preview-token TOKEN`,
never opened automatically). Requires `[mandate.index_hedge] max_contracts`
(refusing `index_hedge_unplaceable`, `index_hedge_over_max`,
`index_hedge_past_neutral` and `index_hedge_rise_loss`; short futures carry
unbounded upside-rally loss and roll manually). Close hedges via
`canary proposals reduce --con-id ID --percent N --include-hedges` (only
over-neutral hedge buy-backs during a mandate breach can execute as armed
`mandate_reduction` rows).

### Keep list

`canary locks lock SYMBOL --role hedge|core` (`unlock`, `list`) excludes all
contracts on `SYMBOL` from portfolio sweeps, forced reduction and budget
reduction (single-symbol `proposals reduce SYMBOL` still works; unreadable keep
lists halt automatic cuts).

## Protective stop exemption and guard

Oversized stops left after partial sales appear as `position_mismatch`
(`short_entry_full` / `short_entry_excess` in `canary orders open`,
`reconcile_required` in `canary positions`). Manual Trader Workstation (TWS)
stops are reported and never altered.

Long stock/ETF sell stops covering at most held shares with no competing
working sells (verified on a complete open-order list) bypass the notional cap
and short-sale gate. For stops Canary itself placed, the daemon links Canary
sales via IBKR one-cancels-all (OCA) groups (or shrinks/cancels the stop first,
refusing the sale if neither confirms) and reconciles live working stops once
two complete reads >= 20 seconds apart confirm held shares dropped (cancelling
at zero/short, or shrinking quantity while preserving trail/trigger; shrinks
wait under `trading.freeze`, cancels proceed). Hand sales while the daemon is
offline remain unguarded until the daemon runs.

### When a sale fails after its stop was changed

If Canary shrank or cancelled its own trailing stop to make room for a Canary
sale that provably never left Canary or was rejected by IBKR (including after a
partial fill, but excluding user-cancelled or expired day sales and fixed
entry-attached stops), Canary tries once on the same trading day to restore
that stop:

- Enlarges a shrunk stop in place or places a new OCA-isolated stop at the same
  trail, TIF and trigger (never below its prior reached trigger, never exceeding
  still-held uncovered shares, and aborting if spot has already traded to/below
  a cancelled stop's trigger).
- Waits until journal, open orders, same-day executions, holdings and live
  price are current (and waits under `trading.freeze` or a per-symbol
  automatic-order lock; keep-list locks do not hold stop restoration back),
  persisting pre-change state across restarts and never attempting a second
  restore.
- Surfaces uncovered share counts, prior stop price and reason via the sale
  error, `ibkr-daemon.log`, `protective_oca.restore` and `stop_not_restored` in
  the app / `canary positions --json`.

## Pre-authorised buckets

`[authority].pre_authorised` (`trailing_stop`, `option_loss_exit`,
`option_profit_trail`, `budget_reduction`, `mandate_reduction`) and
`[cash] pre_authorised` (`cash_sweep`) ship empty. Listing a bucket (with
bumped `policy_version`, after verifying `Phone push: working` via
`canary app push-test`; [the paired app](app.md)) still sends nothing until a
standing authority (`Protection`, or `Fully armed` which drops to `Protection`
during mandate breaches) is signed on a paired device via Canary Desk
(private).

Once armed, each row records a redacted push notice and waits `veto_window`
(default `"30m"`, min `5m`; stops and option exits may bypass the wait when the
drawdown brake is latched, whereas budget/mandate reductions and cash sweeps
always wait in full; `canary proposals veto KEY` cancels that revision, and
re-arming resets full windows). All pins, freeze, preview and limit gates stay
binding (`trading.freeze` holds a current revision once until lifted; ambiguous
sends never retry).

### After a restart

On startup, interrupted pre-authorised attempts settle from the pre-write order
journal:
- Reached IBKR: marked placed.
- Ambiguous disposition or non-protective order (`cash_sweep`): never retried
  (reconcile against broker statements).
- Proven unsent protective/reduction order: retried at most once on the same
  trading day (recording the retry slot before send) with a fresh quote,
  preview and all gates, waiting on unreadable journal/orders/executions,
  blocked rows, `trading.freeze` or manual orders, and aborting permanently if
  revision/arming/day changed or journal/broker proof has any gap.

### Queued authorisations

Lock contract, side, max quantity, limit, worst price and a 1-hour post-open
window via `canary proposals queue prepare KEY REVISION --json` (`list`,
`cancel QUEUE_ID|--all`); once signed within 10 minutes on a paired device via
Canary Desk, the daemon submits it during the next regular open subject to all
standard gates (doing nothing if offline throughout the window).
