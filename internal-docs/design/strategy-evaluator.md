# Strategy evaluator

One evaluator runs every entry of the
[strategy register](strategy-register.md). Each entry is one fund, held while
a trend filter is on and sized to its sleeve's risk allocation
([Risk allocations](mandate-risk-budget.md#risk-allocations)). The core
([core-sleeve.md](core-sleeve.md)) is the first entry it runs.

Strategy one's screen (§11) computes plans and sends nothing.

The code is in `internal/core` and `internal/daemon/strategy_*.go`. The entry
keys are in `internal/risk/register.go`.
Code comments cite the sections below by number, so the numbering is fixed.

## 1. What the evaluator runs

`internal/core` is pure arithmetic. `strategy_target.go` runs it for each entry
and serves the result in the `core.target` shape. So the gate, the forced
reduction, the shadow record and Desk's controller all read one number per
strategy.

`core-ibcf-v1` has its instrument, signal and spec hash compiled in.
`timed-holding-v1` takes them from the entry. The sizing and the windows are in
`core-sleeve.md` §1.

## 2. The entry

The owner writes the entry. A `timed-holding-v1` entry needs the register's
keys plus `isin`, `currency`, `signal`, `band_pct`, `min_order_base` and
`max_value_pct`. Optional keys are `con_id`, `exchange`, `kill_drawdown_k` and
the signal series of §7.

A missing key holds the entry. The hold names the key as
`mandate.strategies.<id>.<key> unwritten`.

## 3. The signal library and the kill rule

An entry's `signal` names a trend filter from the library. The kill rule holds
a strategy once its drawdown passes its bound.

- `trend-sma10m` is the only signal. A second filter is a new library entry,
  with its own lab fixture.
- K is the sleeve's capital at its stage (`stageCapital`). So a bound means
  the same fall at every scale.
- The kill rule is the lab spec's drawdown test, in units of K, marked at each
  decision. No other test of the spec is measured.
- With `kill_drawdown_k` unwritten, a shadow entry (evaluated and recorded
  without acting) runs and says so. A live entry holds, the core included.
- A live bound of 1 K or more refuses the policy file.
- Past the bound, the strategy holds before the month is frozen. Buys stop.
  Only a sale to zero that the month wants is served, for the owner's review.
  The owner suspends the strategy with `stage = "suspended"`.
- A live entry is marked on its own fills (`strategy_kill_live.go`). A hand
  trade is not one of its fills. The live core is marked on its line's whole
  holding.
- A mark belongs to one account, mode, strategy and contract. A mark from
  another scope never counts.
- Unreadable marks, or an unresolved account, hold a live entry. It never reads
  "measured, not breached".
- Marks from v3.25.4 and earlier (`strategy.mark.v1`) count for no scope.

## 4. Parity with the lab

The lab's synthetic fixture (`internal/core/testdata/`) names no instrument. So
it proves the filter and the sizing for every entry on `trend-sma10m`
(`TestParityFixturePinnedToTheSpec`). For `timed-holding-v1`, the owner
writes the entry's `spec_hash` to cite the lab spec, and Canary checks only
its format.

## 5. Where the evaluator stops

- An entry trades in the account's base currency only. Another currency holds
  it. FX sizing and funding by conversion are not built.
- A move beyond 8% needs the instrument's returns proxy to corroborate it. Only
  SPY is read as a proxy. An instrument with no proxy, or with another one,
  holds the month on such a move.
- An entry's holding is what placement puts in its sleeve
  (`mandate-risk-budget.md`, "Placement"). A live or suspended entry holds while
  the owner holds units of its line, or while the order journal cannot be read.
- The daemon's pre-authorised protection sales leave out a line that an entry
  holds alone (`mandateReservedIDs`). The forced reduction still covers it.
  This check is not on Desk's automatic path (`core-sleeve.md` §3).

## 6. Surfaces

`strategy.target`, `canary strategy ID [--refresh] [--json]` and
`canary_strategy` serve any entry's verdict, the way `canary core` serves the
core's.

## 7. The second entry and the signal series

The choices in this section are not owner decisions: the owner left them to
an agent. Their numbers live in `[mandate.strategies.s6-trend]`.

- The fund is a managed-futures fund in its EUR-hedged class. It was chosen
  over a line that would need FX sizing. Its lab spec is `s6_trend_fund`, which
  makes no edge claim. Its kill bound was set in advance by that agent, not
  by a lab run.
- An entry may name a signal series apart from its traded line: an older class
  of the same fund (`signal_isin`, `signal_currency`, `signal_in`;
  `strategy_signal.go`).
- The month is measured on the signal series until the traded line's own closes
  fill the window. The target, the limit and the kill rule use the traded
  line's close.
- A signal line, series or rate that is missing or stale holds the entry.
  Nothing falls back.
- That the older class is the same fund rests on the owner's citation;
  Canary does not check it.

## 8. Verification

Verification uses synthetic data only. `TestOnlyTheDaemonEvaluates`
(`internal/stress`) lists the `internal/core` and `register` functions that
only the daemon may call.

## 9. The replay

The replay checks the rule on the daemon's own history against the lab's
backtest. It is read-only: nothing is frozen, recorded or sent. The JSON stays
outside Git.

Run it monthly, after the month's first session and before the row is sent.
The lab's `replay-compare` exits 1 on a disagreement. That is the lab's tool,
and nothing here checks it.

```sh
canary strategy core --replay 2021-10-01 $(date +%Y-%m-%d) --json > ~/core-replay.json
cd ~/dev/lab && uv run lab replay-table s0_core_sleeve --write --refresh
uv run lab replay-compare s0_core_sleeve ~/core-replay.json   # the spec's line
uv run lab replay-table s0_core_sleeve --symbol IUSE.L --out /tmp/iuse.json && \
  uv run lab replay-compare s0_core_sleeve ~/core-replay.json --lab /tmp/iuse.json   # the traded line
```

- Open for the owner: the lab spec names the Xetra line, the daemon trades the
  London line, and the target differs by up to 4%. Either the spec names London
  or the policy pins the exchange.
- IBKR's close on the thin London line can sit 1 to 2% from other sources. The
  8% guard does not see it.
- IBKR had no bar for one 2025 session. Before the embedded calendar's coverage
  begins, the evaluator reads the series' own dates and cannot name a missing
  session. From 2026 it holds the month.

On order terms, the spec carries no minimum order. The policy writes
`min_order_base`.

## 10. The regime gate

The regime gate turns three market readings into a scale.

The code is in `internal/core/regime_gate.go` and
`internal/daemon/regime_gate.go`. Its numbers are in `[mandate.regime_gate]`,
written once at daemon start as a defaults batch. If that table is absent or
half-written, the gate reads off.

- The three readings are taken on the latest settled US close: SPY above its
  ten-month mean, S&P 500 breadth above `breadth_min_pct`, and HYG above its
  50-close mean.
- The number of readings that are on sets the gate:
  - three on: scale 100;
  - two: `half_scale_pct`;
  - fewer: off, which means no new entries and no adds. Open positions are
    left to their stops.
- A reading flips only after `confirm_closes` closes agree. A stale or missing
  reading counts as off.
- The gate is served on the mandate result and read only by strategy one's
  screen (§11). No register rule reads it. The core and the second entry are
  not scaled, and the owner sleeve is never scaled.

## 11. Strategy one's screen

Strategy one's screen is rule `strong-names-v1`
(`internal/core/strong_names.go`). It is served as `strategy.one`, through
`canary strategy-one` and `canary_strategy_one`. The screen sizes plans and
proposes, previews and sends nothing.

- Its numbers are compiled. A change is a new rule and a new lab spec version
  (`s7_strong_names`).
- No register entry names the rule, and the loader refuses a zero allocation.
  The rule is not in the register's catalogue (`register.Catalogue`), so an
  entry naming it would hold as not compiled. An allocation alone sends
  nothing.
- Not built: the trailing stop, which needs a live sleeve's entry record; the
  five-session judgement of an add; names outside the S&P 500.
