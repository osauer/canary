# Strategy evaluator

One evaluator runs every entry of the strategy register: one fund, held while a
trend filter is on, sized to its sleeve's risk allocation. The core is its first
instance. Read this before changing `internal/core`,
`internal/daemon/strategy_*.go` or the entry keys in `internal/risk/register.go`.

State, checked against the code 2026-12-06 10:07 CET: §1 to §10 are built.
Strategy one's screen (§11) computes plans and sends nothing. Code cites the
section numbers; they stay fixed.

## 1. What the evaluator runs

`internal/core` is pure arithmetic. `strategy_target.go` runs it per entry and
serves the `core.target` shape, so the gate, the forced reduction, the shadow
record and Desk's controller read one number per strategy. `core-ibcf-v1` has
its instrument, signal and spec hash compiled. `timed-holding-v1` takes them
from the entry. The sizing and windows are in `core-sleeve.md` §1.

## 2. The entry

The owner writes it. A `timed-holding-v1` entry needs the register's keys plus
`isin`, `currency`, `signal`, `band_pct`, `min_order_base`, `max_value_pct`;
optional `con_id`, `exchange`, `kill_drawdown_k` and the signal series of §7. A
missing key holds the entry, named `mandate.strategies.<id>.<key> unwritten`.

## 3. The signal library and the kill rule

- `trend-sma10m` is the only signal. A second filter is a new library entry with
  its own lab fixture.
- The kill rule is the lab spec's drawdown test in units of K, marked at each
  decision; no other test of the spec is measured. K is the sleeve's capital
  at its stage (`stageCapital`), so a bound means the same fall at every scale.
- `kill_drawdown_k` unwritten: a shadow entry runs and says so; a live entry
  holds, the core included. A live bound of 1 K or more refuses the file.
- Past the bound the strategy holds before the month is frozen: buys stop, only
  a sale to zero the month wants is served, for the owner's review, and the
  owner suspends with `stage = "suspended"`.
- A live entry is marked on its own fills (`strategy_kill_live.go`); a hand
  trade is not one. The live core is marked on its line's whole holding.
- A mark belongs to one account, mode, strategy and contract. Another scope's
  mark never counts. Unreadable marks or an unresolved account hold a live
  entry; it never reads "measured, not breached".
- Marks of v3.25.4 and earlier (`strategy.mark.v1`) count for no scope.

## 4. Parity with the lab

The lab's synthetic fixture (`internal/core/testdata/`) names no instrument, so
it proves the filter and sizing for every entry on `trend-sma10m`
(`TestParityFixturePinnedToTheSpec`). For `timed-holding-v1` the entry's
`spec_hash` is the owner's citation; Canary checks only its shape.

## 5. Where the evaluator stops

- An entry trades in the account's base currency only; another currency holds
  it. FX sizing and funding by conversion are not built.
- A move beyond 8% needs the instrument's returns proxy to corroborate it.
  Only SPY is read as a proxy: an instrument with no proxy, or with another
  one, holds the month on such a move.
- An entry's holding is what placement puts in its sleeve
  (`mandate-risk-budget.md`, "Placement"). While the owner holds units of its
  line, or the order journal cannot be read, a live or suspended entry holds.
- The daemon's pre-authorised protection sales leave out a line an entry holds
  alone (`mandateReservedIDs`). The forced reduction still covers it. The
  check is not on Desk's automatic path (`core-sleeve.md` §3).

## 6. Surfaces

`strategy.target`, `canary strategy ID [--refresh] [--json]` and
`canary_strategy` serve any entry's verdict as `canary core` serves the core's.

## 7. The second entry and the signal series

Owner instruction 2026-10-19 07:07 CEST delegated these to the integrating
session. The numbers live in `[mandate.strategies.s6-trend]`.

- The fund is a managed-futures fund in its EUR-hedged class, chosen over a line
  that would need FX sizing. The lab spec is `s6_trend_fund`, no edge claim.
  Its kill bound was set a priori by that session, not by a lab run.
- An entry may name a signal series apart from its traded line (`signal_isin`,
  `signal_currency`, `signal_in`; `strategy_signal.go`): an older class of the
  same fund. The month is measured on it until the traded line's own closes fill
  the window. The target, limit and kill rule use the traded line's close.
- A signal line, series or rate that is missing or stale holds the entry.
  Nothing falls back. "Same fund" is the owner's citation, not Canary's check.

## 8. Verification

Synthetic data only. `TestOnlyTheDaemonEvaluates` (`internal/stress`) lists the
`internal/core` and `register` functions only the daemon may call.

## 9. The replay

The replay checks the rule on the daemon's own history against the lab's
backtest (owner, 2026-10-19 07:58 CEST). It is read-only: nothing is frozen,
recorded or sent. Run it monthly, after the month's first session and before
the row is sent; the lab's `replay-compare` exits 1 on a disagreement (the
lab's tool, not checked here). The JSON stays outside Git.

```sh
canary strategy core --replay 2021-10-01 $(date +%Y-%m-%d) --json > ~/core-replay.json
cd ~/dev/lab && uv run lab replay-table s0_core_sleeve --write --refresh
uv run lab replay-compare s0_core_sleeve ~/core-replay.json   # the spec's line
uv run lab replay-table s0_core_sleeve --symbol IUSE.L --out /tmp/iuse.json && \
  uv run lab replay-compare s0_core_sleeve ~/core-replay.json --lab /tmp/iuse.json   # the traded line
```

First run, 2026-10-19: the rule agrees; three data findings.

- Open for the owner: the lab spec names the Xetra line, the daemon trades the
  London line, and the target differs by up to 4%. Either the spec names London
  or the policy pins the exchange.
- IBKR's close on the thin London line can sit 1 to 2% from other sources. The
  8% guard does not see it.
- IBKR had no bar for one 2025 session. Before the embedded calendar's
  coverage the evaluator reads the series' own dates and cannot name a missing
  session; from 2026 it holds the month.

Terms: the spec carries no minimum order; the policy writes `min_order_base`.

## 10. The regime gate

Owner, 2026-11-03 13:29 CET. Code: `internal/core/regime_gate.go`,
`internal/daemon/regime_gate.go`. Numbers: `[mandate.regime_gate]`, written once
at daemon start as a defaults batch. Absent or half-written, the gate reads off.

- Three readings on the latest settled US close: SPY above its ten-month mean,
  S&P 500 breadth above `breadth_min_pct`, HYG above its 50-close mean.
- Three on: scale 100. Two: `half_scale_pct`. Fewer: off, no new entries and no
  adds; open positions are left to their stops.
- A reading flips only after `confirm_closes` closes agree. A stale or missing
  reading counts off.
- It is served on the mandate result and read by strategy one's screen (§11)
  only; no register rule reads it. The core and the second entry are not
  scaled, and the owner sleeve is never scaled.

## 11. Strategy one's screen

Owner, 2026-11-03 13:29 CET. Rule `strong-names-v1`
(`internal/core/strong_names.go`), served as `strategy.one` (`canary
strategy-one`, `canary_strategy_one`).

- Its numbers are compiled; a change is a new rule and lab spec version
  (`s7_strong_names`).
- No register entry names the rule, and the loader refuses a zero allocation.
  The screen sizes plans and proposes, previews and sends nothing. The rule is
  not in the register's catalogue (`register.Catalogue`), so an entry naming it
  would hold as not compiled: an allocation alone sends nothing.
- Not built: the trailing stop, which needs a live sleeve's entry record; the
  five-session judgement of an add; names outside the S&P 500.
