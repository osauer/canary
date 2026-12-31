# Glossary

Updated: 2026-12-27 11:00 CET

Canonical definitions of Canary's broker, risk, market-state and storage terms,
linked to the page that owns each contract.

## Authority and orders

- Advisory: a check that warns and logs without refusing or authorising an
  order (rulebook verdicts, drawdown warn tier, cadence reminders;
  [The rulebook](rulebook.md#advisory-verdicts)).
- Submit authority: your decision to send an order (for one exact transaction,
  a pre-authorised bucket you listed and armed, or a queued authorisation you
  signed). Policy verdicts, proposals, alerts and preview tokens never grant it
  ([Gated orders](../operate/orders.md)).
- Pre-authorised bucket: a close/reduce bucket listed under
  `[authority].pre_authorised` in `protection-policy.toml` (`trailing_stop`,
  `option_loss_exit`, `option_profit_trail`, `budget_reduction`,
  `mandate_reduction`) or `cash_sweep` under `[cash].pre_authorised`; ships
  empty ([Protection](../operate/protection.md#pre-authorised-buckets)).
- Arming: standing authority signed on a paired device for one account via
  Canary Desk (private); `Protection` covers pre-authorised buckets, while
  `Fully armed` also permits Desk risk-adding buys. Open-source installs stay
  unarmed, so every row awaits manual confirmation.
- Veto window: delay between a pre-authorised row's alert and daemon submission
  (`[authority] veto_window`, default `30m`, minimum `5m`; re-arming resets a
  full window on every row; [Protection](../operate/protection.md)).
- Preview token: daemon-signed single-use receipt (10-minute for orders,
  5-minute for option exercises) of one Interactive Brokers (IBKR) WhatIf
  preview; required for submission, never submit authority
  ([Gated orders](../operate/orders.md#required-authority)).
- Freeze: `trading.freeze`, an interactive-terminal-only runtime switch that
  blocks new orders and order modifications while leaving cancels subject to
  normal route/journal checks.
- Agent origin: adapter-stamped origin on broker writes when agent environment
  markers or non-TTY stdin are present (`CANARY_AGENT_CONTEXT` in
  [configuration reference](../reference/config.md)); cannot spoof a human TTY.
- Holding lock: keep-list entry (`canary locks lock SYMBOL --role hedge|core`)
  exempting all contracts on that underlying from bulk and automatic cuts (and
  halting automatic cuts if unreadable).
- Paper and live: determined solely by the broker-confirmed account ID (`DU*`
  is paper; any other is live; port numbers are pre-handshake display hints
  only).
- Managed account: account ID advertised by IB Gateway or Trader Workstation
  (TWS) on handshake; multi-account logins require pinning `[gateway].account`.
- WhatIf: IBKR's non-transmitting margin and commission simulation run during
  order previews and `canary add` sizing.

## Capital and the mandate

- NLV: net liquidation value in the account's base currency as reported by the
  gateway.
- Buying power: broker-reported purchasing capacity; ignored by all Canary
  limits.
- Effective risk capital: `min(declared_risk_capital, equity - protected_floor)`;
  never raised automatically by profits or deposits
  ([Writing a risk policy](risk-policy.md)).
- Capital event: declared deposit, withdrawal or reconciliation sign-off used
  to adjust peak equity so external cash flows create neither false peaks nor
  false drawdowns.
- Drawdown ladder: `warn` (advisory) and `block` (the drawdown brake refusing
  risk-adding orders) measured as percent of declared risk capital consumed
  from the cash-flow-adjusted equity peak
  ([Writing a risk policy](risk-policy.md#the-drawdown-brake)).
- Mandate: optional `[mandate]` policy table bounding whole-book maximum loss,
  target volatility and single-name gap shock ([Concepts](concepts.md#mandate)).
- Risk base and budget base: risk base is equity minus `tax_reserve_base`;
  budget base is its cash-flow-adjusted high-water mark from `started_at`.
- Loss measure and loss room: loss measure sums long non-protection option
  value, stopped share loss-to-stop, and 10%-move (or stopped) index-hedge
  future loss; loss room is `max_loss_pct` of budget base minus taken drawdown
  ([Concepts](concepts.md#mandate)).
- Risk budget: `vol_target_pct` annualised volatility allowance on budget base,
  scaling down with remaining loss room.
- Sleeve and risk allocation: risk-accounting partitions (`owner`, `core`,
  `overlay`) and their shares of the risk budget (exceeding an allocation
  refuses stock/ETF adds and warns option buys).
- Forced reduction: reduce-only batch cutting loss measure back to 95% of loss
  room ([Protection](../operate/protection.md#forced-reduction)).
- Regime gate: 3-indicator settled-close score sizing
  [`canary strategy-one`](../reference/cli.md#canary-strategy-one) (Canary's
  read-only leadership and entry-plan screen); distinct from Regime stage
  ([Concepts](concepts.md#mandate)).
- Index hedge: short Micro E-mini S&P 500 futures offsetting a 10% S&P drop;
  never opened automatically ([Writing a risk policy](risk-policy.md#what-each-section-governs)).
- Cash sweep: optional `[cash.sweep]` bucket investing settled surplus cash in
  same-currency short-dated government bills ([Cash management](../operate/cash.md)).

## Measurements

- Sensor, freshness and last-good: daemon-owned measurements carrying source
  timestamps and health states; failed refreshes leave the last complete
  reading (`last-good`) visible at its original timestamp without inventing
  zeros ([Sensors](sensors.md#read-the-state-before-the-number)).
- Semantic fingerprint: hash of classified state (ignoring raw ticks, prose and
  timestamps) used to deduplicate alerts and journal events.
- Regime stage: broad-market verdict (`quiet`, `early_warning`,
  `confirmed_stress`, `panic`, `stabilization`, `opportunity`, or
  `data_quality` when inputs are incomplete or contradictory).
- Zero gamma: spot level where modelled option-hedging convexity flips sign
  (nearest crossing reported; [Concepts](concepts.md#gamma)).
- Open interest, Greeks and implied move: strike contract count, gateway model
  delta/gamma/theta/vega (null when absent, never zero), and 1-sigma move
  `spot * IV * sqrt(DTE/365)`.
- Breadth: share of S&P 500 constituents above 50- and 200-day moving averages
  plus 52-week highs/lows ([Concepts](concepts.md#breadth)).
- Allocation, look-through and GICS sector: signed market-value share of NLV by
  asset class and Global Industry Classification Standard sector (distinct from
  delta-weighted exposure), decomposing `SPY`, `QQQ` and `IWM` into dated
  sector weights ([Concepts](concepts.md#portfolio-allocation)).
- Borrow stress, LULD and Reg SHO: short-borrow flags
  (`borrow_inventory_tight`, `borrow_fee_extreme`), US single-stock Limit
  Up-Limit Down pauses, and Nasdaq's SEC Regulation SHO settlement-failure
  threshold list ([Concepts](concepts.md#market-events)).
- Theta hygiene: protection bucket flagging near-expiry options whose remaining
  value is predominantly extrinsic time value.
- R-multiple and fixed-fractional sizing: `|target - entry| / |entry - stop|`
  and fixed-%-NLV per-trade risk (neither is computed by Canary).

## Records and policy files

- Local decision record vs broker execution evidence: local events record what
  Canary observed or attempted; only broker confirmations and Flex statements
  prove market execution.
- Finality: whether an upstream publisher can still restate a figure (restated
  Flex reports are stored as distinct versions).
- Unapproved and shadow: `unapproved` marks an undecided policy placeholder
  (never zero or a default); `shadow` evaluates and logs rows without
  permitting preview or submission.
- Content fingerprint: hash of normalised policy values invariant to comments
  and whitespace ([Trading policy](policy.md#how-policy-versions-behave)).
- Daemon, journal, event, observation, current state, source of record and
  transaction: `canary daemon` owns `daemon.db` (`current state`, immutable
  `event` and `observation` rows with `decision_eligible=false` on imported
  history, and append-only order `journal` chains), while policy TOMLs and raw
  Flex XMLs remain separate sources of record ([Architecture](../internals/architecture.md),
  [Storage](../internals/storage.md)).
