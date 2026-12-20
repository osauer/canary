# Internal docs

One page per contract an agent must read before changing the code it names:
the guarantees, refusals and prohibitions, who owns the state, where each
policy number lives, and the owner's decisions, stated as rules without who
decided them when. What the code can say lives next to it, in package and
type comments; history and provenance live in Git.

- Code and tests say what Canary does. A page that disagrees with tested
  behaviour is wrong: fix the page in the same change.
- A page carries no "checked against the code" stamp: nobody refreshes one,
  and it would claim a check that never happened.
- Public handbook pages live in `docs/docs/`. Agent instructions live in the
  root `AGENTS.md`.
- `design/broker-coverage.md` is generated from `internal/daemon/coverage.go`
  (`make docs-regen`).

## Orders and authority

| Page | Covers |
|---|---|
| [agent-origin-gating](design/agent-origin-gating.md) | The origin every broker write carries, and the one write gate |
| [risk-policy](design/risk-policy.md) | The risk constitution: capital, drawdown brake, order limits, delta-reducing exits |
| [trading-rulebook](design/trading-rulebook.md) | The 20 rules, their thresholds and what each verdict may do |
| [position-add](design/position-add.md) | How `canary add` sizes and reviews a purchase |
| [protective-stop-guard](design/protective-stop-guard.md) | How a protective stop passes the gates, never oversells, and which orders may be good-till-cancelled |
| [option-exit-policy](design/option-exit-policy.md) | Exits proposed for held long options |
| [long-option-exits](design/long-option-exits.md) | The requirements those exits must meet (LO ids) |
| [budget-governor](design/budget-governor.md) | Reductions of option premium above the owner's budget |
| [queued-authorisations](design/queued-authorisations.md) | Orders the owner signs for Canary to send in a later window |
| [desk-execution](design/desk-execution.md) | Desk's request and receipt contract, prepared proposals, and the standing mandate for automatic orders |
| [tws-order-control](design/tws-order-control.md) | Cancelling or changing an order entered by hand in TWS |
| [order-staging](design/order-staging.md) | Writing an untransmitted order to TWS for a person to transmit there |
| [bond-orders](design/bond-orders.md) | Buying and selling one bill or bond by ISIN or CUSIP, and bond risk measures |
| [us-23x5-trading](design/us-23x5-trading.md) | Overnight US stock trading: no night orders, and what is open |

## Mandate and strategies

| Page | Covers |
|---|---|
| [mandate-risk-budget](design/mandate-risk-budget.md) | The loss room, the additions gate and the forced reduction |
| [strategy-register](design/strategy-register.md) | The owner's list of machine strategies and their stages |
| [strategy-evaluator](design/strategy-evaluator.md) | The one evaluator that runs every register entry |
| [core-sleeve](design/core-sleeve.md) | The rule-based index sleeve |
| [index-hedge](design/index-hedge.md) | The short index future that hedges the book |
| [decision-scorecard](design/decision-scorecard.md) | Evidence per sleeve that its trades carry information |
| [regime-calibration](design/regime-calibration.md) | Which reds confirm stress, severity caps, the decision corpus |

## Cash, statements and platform

| Page | Covers |
|---|---|
| [cash-sweep](design/cash-sweep.md) | Idle cash into same-currency bills, and back |
| [currency-leveling](design/currency-leveling.md) | Conversions that repay a borrowed currency |
| [post-trade-truth](design/post-trade-truth.md) | Statements as the authority; reconciliation of declared capital |
| [fx-contribution](fx-contribution.md) | Currency's share of the account's change, and the Flex setup |
| [platform-settings](design/platform-settings.md) | Runtime preferences: owner, who may change which key |
| [broker-coverage](design/broker-coverage.md) | What IBKR and OpenD each supply (generated) |
| [broker-opend](design/broker-opend.md) | Reading a Futu or moomoo account; trading is not built |
| [localisation](design/localisation.md) | Translated site; product translation is not built |

## Guide

| Page | Covers |
|---|---|
| [tws-simulator](guides/tws-simulator.md) | The simulated TWS, `canary-sim` and the simulator tier |
