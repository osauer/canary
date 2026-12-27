# Glossary

Updated: 2026-12-27 11:00 CET

The meaning each term has in Canary, in one or two sentences, with the page
where the term does its work. Other pages use these terms without defining
them again.

## Authority and orders

- **Advisory:** a result that warns and is recorded but cannot refuse or send
  an order. The rulebook's verdicts, the drawdown warn tier and cadence
  reminders are advisory. See [The rulebook](rulebook.md#advisory-verdicts).
- **Submit authority:** your decision to send an order: for one transaction,
  for a pre-authorised bucket you listed and armed, or for a queued
  authorisation you signed. A policy result, proposal, alert, preview or
  token is evidence and never that authority. See
  [Gated orders](../operate/orders.md).
- **Pre-authorised bucket:** a protection bucket listed under
  `[authority].pre_authorised` in the protection policy (`trailing_stop`,
  `option_loss_exit`, `option_profit_trail`, `budget_reduction`,
  `mandate_reduction`), or the cash sweep under `[cash].pre_authorised`. The
  list is empty by default. See
  [Protection](../operate/protection.md#pre-authorised-buckets).
- **Arming:** the standing authority that lets Canary place pre-authorised
  rows itself. You sign it once on a paired device for one account. Protection
  covers the pre-authorised rows; Fully armed also lets Canary Desk send buys
  that add risk. Only Canary Desk, a private project, can sign an arming, so
  in an open-source install every such row waits for you.
- **Veto window:** the time between a pre-authorised row's notice and Canary
  placing it, in which you can stop it: `[authority] veto_window`, 30 minutes
  by default and at least 5. A new arming starts a full window for every row.
  See [Protection](../operate/protection.md).
- **Preview token:** a daemon-signed record of one order preview. Submitting
  needs a submit-eligible token; minting one sends nothing to the broker. See
  [Gated orders](../operate/orders.md#required-authority).
- **Freeze:** `trading.freeze`, a runtime setting that blocks every new order
  and every change to a working order. It does not block a cancel, which any
  other blocker still refuses. Only `canary settings set` from an interactive
  terminal changes it.
- **Agent origin:** the label an adapter stamps on a broker-write request. Any
  agent marker in the environment, or a non-terminal stdin, makes the process
  an agent, and no environment variable can claim a human origin. See
  `CANARY_AGENT_CONTEXT` in the [configuration reference](../reference/config.md).
- **Holding lock:** a name on your keep list, set with
  `canary locks lock SYMBOL --role hedge|core`. Automatic reductions and
  sweeps leave every contract of a locked underlying alone, and wait when the
  list cannot be read.
- **Paper and live:** decided by the account: an id starting `DU` is paper,
  any other is live. Before the account is known the port gives a display
  guess only, never trading authority.
- **Managed account:** an account the gateway advertises after the handshake.
  With `[gateway].account` empty the daemon detects the account from that
  list; a login that carries several needs the pin.
- **WhatIf:** IBKR's check that reports an order's commission and margin
  effect without placing it. Canary asks for one on an order preview and when
  it sizes a stock addition.

## Capital and the mandate

- **NLV:** net liquidation value, the account's liquidating value in base
  currency as the gateway reports it.
- **Buying power:** the gateway's figure for how much you could buy. No limit
  in Canary reads it.
- **Effective risk capital:** the lesser of declared risk capital and equity
  above the protected floor. Deposits and profits never raise it; a policy
  revision does. See [Writing a risk policy](risk-policy.md).
- **Capital event:** a deposit, withdrawal or reconcile fact you declare
  against the risk policy. Adjusted equity subtracts declared flows, so a
  deposit creates no false peak and a withdrawal no false drawdown.
- **Drawdown ladder:** two tiers, warn and block, each a percent of declared
  risk capital consumed from the cash-flow-adjusted equity peak. Warn is
  advisory. Block is the drawdown brake: it refuses orders that add risk. See
  [Writing a risk policy](risk-policy.md#the-drawdown-brake).
- **Mandate:** the risk policy's `[mandate]` table: the largest loss you
  tolerate, the risk budget and the one-name gap stress. See
  [Concepts](concepts.md#mandate).
- **Risk base and budget base:** the risk base is equity after the tax
  reserve. The budget base is its high-water mark, moved by deposits and
  withdrawals since the mandate's start. Mandate percentages are shares of the
  budget base.
- **Loss measure:** what the book stands to lose by the mandate's count. See
  [Concepts](concepts.md#mandate) for what counts.
- **Loss room:** `max_loss_pct` of the budget base, less the drawdown already
  taken.
- **Risk budget:** the risk the mandate lets the whole book carry:
  `vol_target_pct` a year of the budget base, shrinking with the room left.
- **Sleeve:** a part of the book for risk accounting: `owner` for what you
  trade yourself, `core` and `overlay` for the rule-based strategies.
- **Risk allocation:** a sleeve's share of the risk budget. A stock or ETF
  addition that takes a sleeve over its allocation is refused; an option buy
  that does so carries a warning.
- **Forced reduction:** the mandate's batch of reduce-only orders that cuts
  the book back inside the loss room. See
  [Protection](../operate/protection.md#forced-reduction).
- **Regime gate:** three daily readings that scale strategy one's trade
  plans. It is separate from the regime stage and changes no order. See
  [Concepts](concepts.md#mandate).
- **Index hedge:** a short position in Micro E-mini S&P 500 futures sized so
  that a 10% S&P fall leaves the book about even. Canary never sells one on
  its own. It differs from the index puts the rulebook counts as protection.
  See [Writing a risk policy](risk-policy.md#what-each-section-governs).
- **Cash sweep:** the bucket that buys short-dated bills with cash above your
  reserve and redeems them when the cash is needed. It stays off until you
  write `[cash.sweep]`. See [Cash management](../operate/cash.md).

## Measurements

- **Sensor:** a measurement the daemon keeps current, with its observation
  time, source health and freshness. See [Sensors](sensors.md).
- **Freshness:** whether evidence is recent enough for the decision at hand,
  reported as a state. See
  [Sensors](sensors.md#read-the-state-before-the-number).
- **Last-good:** the most recent complete result a sensor published. A failed
  refresh leaves it visible with its original time.
- **Semantic fingerprint:** a hash over a result's classified state, not its
  prices, times or wording. Monitors use it to skip a repeat alert.
- **Regime stage:** the broad-market label on the regime result: `quiet`,
  `early_warning`, `confirmed_stress`, `panic`, `stabilization`,
  `opportunity` or `data_quality`. The last means required evidence is
  missing or contradictory; it is not a mild stress reading.
- **Zero gamma:** a price at which the modelled signed gamma exposure changes
  sign, under the stated positioning assumption. Several can exist; Canary
  shows the one nearest spot. See [Concepts](concepts.md#gamma).
- **Open interest:** option contracts outstanding at a strike. Missing open
  interest is unknown, never zero.
- **Greeks:** delta, gamma, theta and vega per option leg, reported when the
  gateway delivered a model tick. A missing Greek is null, never zero.
- **Implied move:** the one-sigma expected move by expiry,
  `spot × IV × √(DTE/365)`.
- **Breadth:** the share of S&P 500 stocks above their 50- and 200-day
  averages, with 52-week highs and lows. See [Concepts](concepts.md#breadth).
- **Allocation:** signed market value by asset class and sector as a share of
  NLV. It differs from exposure, which weights a position by what moves it: a
  long put is an asset in allocation and short the market in exposure.
- **Look-through:** spreading a held index fund over its sector weights
  instead of counting it as one line. See
  [Concepts](concepts.md#portfolio-allocation).
- **GICS sector:** the Global Industry Classification Standard sectors used by
  the allocation tables.
- **Borrow stress:** the two short-borrow flags, `borrow_inventory_tight` and
  `borrow_fee_extreme`. See [Concepts](concepts.md#market-events).
- **LULD:** limit up-limit down, the US volatility pause on one name.
- **Reg SHO:** the SEC short-sale rule whose threshold list Canary reads from
  Nasdaq only.
- **Theta hygiene:** the protection bucket that flags near-dated options to
  close or reduce. It skips an option whose value is mostly intrinsic, because
  theta erodes only time value.
- **R-multiple and fixed-fractional sizing:** reward over risk,
  `|target − entry| ÷ |entry − stop|`, and risking a fixed percent of NLV per
  trade. Canary computes neither.

## Records and policy files

- **Local decision record:** what Canary observed, evaluated or attempted. It
  explains context and is not evidence of what the broker executed.
- **Broker execution evidence:** the broker's confirmations and statements.
  Only they establish what executed.
- **Finality:** whether a value's source can still revise it. A figure can be
  current and not final, which is why a restated broker statement is kept as
  its own version.
- **Unapproved:** a choice in the risk policy that you have not made. It is
  not zero and not a default.
- **Shadow:** evaluated and recorded without acting.
- **Content fingerprint:** an id derived from a policy file's normalised
  values. Comments and formatting do not change it. See
  [Trading policy](policy.md#how-policy-versions-behave).
- **Daemon:** the long-running `canary daemon` process. It owns the broker
  connection, the store, the schedulers and every evaluation; the CLI, MCP
  server and app read its results. See
  [Architecture](../internals/architecture.md).
- **Journal:** the local record of what Canary attempted and what the broker
  answered. Entries are never rewritten; a week after an order closes, only the
  broker's repeated answers are thinned out. Order rows bind each lifecycle
  event to its broker route.
- **Event:** an immutable local record of something observed, decided or
  attempted.
- **Observation:** a retained measurement from a named source, kept apart from
  any conclusion drawn from it. Imported history is marked
  `decision_eligible=false` and never seeds a current verdict.
- **Current state:** the latest accepted version of a fact, which the running
  product uses.
- **Source of record:** the one place allowed to hold the current version of a
  kind of fact: your policy files, retained broker statements, or
  `daemon.db`. See [Storage](../internals/storage.md).
- **Transaction:** on the storage page, database changes that commit or fail
  together. Elsewhere, one trade.
