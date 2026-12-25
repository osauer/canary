# Internal docs

These pages are for contributors. Canary runs one Interactive Brokers (IBKR)
account, and the pages call that account's holder the owner. Each page states
the rules a part of Canary must keep: what it guarantees, what it refuses,
who owns its state and where its policy numbers live. Read the page for a
subsystem before you change it.

The code and its tests say what Canary does. Where a page disagrees with
tested behaviour, the page is wrong: fix it in the same change. Details the
code can state for itself live in package and type comments, and history
lives in Git.

The public handbook is in `docs/docs/`, and instructions for coding agents are
in the root `AGENTS.md`. `design/broker-coverage.md` is generated from
`internal/daemon/coverage.go` by `make docs-regen`; do not edit it by hand.

## Orders and authority

| Page | Covers |
|---|---|
| [agent-origin-gating](design/agent-origin-gating.md) | The origin every broker write carries, and the one gate all writes pass |
| [risk-policy](design/risk-policy.md) | Capital, the drawdown brake, order limits and delta-reducing exits |
| [trading-rulebook](design/trading-rulebook.md) | The 20 trading rules, their thresholds and what each verdict may do |
| [position-add](design/position-add.md) | How `canary add` sizes and reviews a purchase |
| [protective-stop-guard](design/protective-stop-guard.md) | How a protective stop passes the gates without overselling, and which orders may be good-till-cancelled |
| [option-exit-policy](design/option-exit-policy.md) | The exits Canary proposes for long options you hold |
| [long-option-exits](design/long-option-exits.md) | The requirements those exits must meet, each numbered with an `LO-` identifier |
| [budget-governor](design/budget-governor.md) | Cutting option premium that runs over the owner's budget |
| [queued-authorisations](design/queued-authorisations.md) | Orders the owner signs now for Canary to send in a later window |
| [desk-execution](design/desk-execution.md) | How Desk, the owner's separate console that drives Canary, asks for an order and gets a receipt; prepared proposals; and the standing mandate for automatic orders |
| [tws-order-control](design/tws-order-control.md) | Cancelling or changing an order someone entered by hand in TWS (Trader Workstation, IBKR's desktop trading app) |
| [order-staging](design/order-staging.md) | Writing an untransmitted order into TWS for a person to transmit |
| [bond-orders](design/bond-orders.md) | Buying and selling a single bill or bond by ISIN or CUSIP, and how bond risk is measured |
| [us-23x5-trading](design/us-23x5-trading.md) | Overnight US stock trading: Canary sends no night orders, and the questions still open |

## Mandate and strategies

| Page | Covers |
|---|---|
| [mandate-risk-budget](design/mandate-risk-budget.md) | How much the book may lose, the gate on additions, and the forced reduction |
| [strategy-register](design/strategy-register.md) | The owner's list of machine strategies and the stage each one is at |
| [strategy-evaluator](design/strategy-evaluator.md) | The single evaluator that runs every strategy in the register |
| [core-sleeve](design/core-sleeve.md) | The core sleeve: one S&P 500 index fund, held while a monthly trend filter is on |
| [index-hedge](design/index-hedge.md) | The short index future that hedges the book |
| [decision-scorecard](design/decision-scorecard.md) | The evidence, per sleeve, that its trades carry information |
| [regime-calibration](design/regime-calibration.md) | Which red signals confirm market stress, the caps on severity, and the record of decisions |

## Cash, statements and platform

| Page | Covers |
|---|---|
| [cash-sweep](design/cash-sweep.md) | Moving idle cash into bills in the same currency, and back |
| [currency-leveling](design/currency-leveling.md) | Currency conversions that repay a borrowed currency |
| [post-trade-truth](design/post-trade-truth.md) | Broker statements as the final word, and reconciling declared capital |
| [fx-contribution](design/fx-contribution.md) | How much of the account's change came from currency moves, and the Flex query it needs |
| [platform-settings](design/platform-settings.md) | Runtime settings: who owns them and who may change which key |
| [broker-coverage](design/broker-coverage.md) | What IBKR and OpenD each supply (generated) |
| [broker-opend](design/broker-opend.md) | Reading a Futu or moomoo account through OpenD, Futu's local gateway; trading through it is not built |

## Guide

| Page | Covers |
|---|---|
| [tws-simulator](guides/tws-simulator.md) | The simulated TWS, `canary-sim`, and the simulator test tier |
| [daemon-shape](guides/daemon-shape.md) | What may live in `internal/daemon` and what belongs in a part, and how to move code out |
