# Internal docs

One page per subsystem. Each page opens with what the thing is, who should
read it and its state with the date it was last checked against the code, then
gives the contract, the owner's dated decisions, and what is open or not
built. Read the page before changing the code it names.

- Code and tests say what Canary does. A page that disagrees with tested
  behaviour is wrong: fix the page in the same change.
- A page holds only what the code cannot say: guarantees, refusals, who owns
  the state, where each policy number lives, why a choice was made. History
  lives in git. These pages were cut to that on 2026-12-06 10:20 CET; the
  longer texts are at commit `5ca14221`.
- Public handbook pages live in `docs/docs/`. Contracts an agent loads before
  a change live in `.agents/docs/`.
- `design/broker-coverage.md` is generated from `internal/daemon/coverage.go`
  (`make docs-regen`).

## Orders and authority

| Page | Covers |
|---|---|
| [agent-origin-gating](design/agent-origin-gating.md) | The origin every broker write carries, and the one write gate |
| [risk-policy](design/risk-policy.md) | The risk constitution: capital, drawdown brake, order limits, delta-reducing exits |
| [trading-rulebook](design/trading-rulebook.md) | The 20 rules, their thresholds and what each verdict may do |
| [position-add](design/position-add.md) | How `canary add` sizes and reviews a purchase |
| [protective-stop-guard](design/protective-stop-guard.md) | How a protective stop passes the gates and never oversells |
| [protection-trailing-stop-tif](design/protection-trailing-stop-tif.md) | Which orders may be good-till-cancelled |
| [option-exit-policy](design/option-exit-policy.md) | Exits proposed for held long options |
| [long-option-exits](design/long-option-exits.md) | The requirements those exits must meet (LO ids) |
| [strategy-groups](design/strategy-groups.md) | Multi-leg option positions handled as one unit and one order |
| [budget-governor](design/budget-governor.md) | Reductions of option premium above the owner's budget |
| [queued-authorisations](design/queued-authorisations.md) | Orders the owner signs for Canary to send in a later window |
| [prepared-proposals](design/prepared-proposals.md) | How Desk prepares one exact proposal and submits that preview once |
| [desk-execution](design/desk-execution.md) | The request and receipt contract for Desk's controller |
| [desk-automatic-authority](design/desk-automatic-authority.md) | The standing mandate for orders without a confirmation each |
| [tws-order-control](design/tws-order-control.md) | Cancelling or changing an order entered by hand in TWS |
| [order-staging](design/order-staging.md) | Writing an untransmitted order to TWS for a person to transmit there |
| [bond-orders](design/bond-orders.md) | Buying and selling one bill or bond by ISIN or CUSIP |

## Mandate and strategies

| Page | Covers |
|---|---|
| [mandate-risk-budget](design/mandate-risk-budget.md) | The loss room, the additions gate and the forced reduction |
| [strategy-register](design/strategy-register.md) | The owner's list of machine strategies and their stages |
| [strategy-evaluator](design/strategy-evaluator.md) | The one evaluator that runs every register entry |
| [core-sleeve](design/core-sleeve.md) | The rule-based index sleeve |
| [index-hedge](design/index-hedge.md) | The short index future that hedges the book |
| [portfolio-plan](design/portfolio-plan.md) | The single next action across book and watchlist |
| [watchlist](design/watchlist.md) | The daemon-owned list of up to 20 stocks |
| [volume-turn](design/volume-turn.md) | `canary setups`: volume turn, call discovery, markouts |

## Cash and financing

| Page | Covers |
|---|---|
| [cash-sweep](design/cash-sweep.md) | Idle cash into same-currency bills, and back |
| [currency-leveling](design/currency-leveling.md) | Conversions that repay a borrowed currency |
| [bond-risk](design/bond-risk.md) | Rate and credit measures for held bonds; limits await owner numbers |
| [securities-lending](design/securities-lending.md) | Reported loans and lending income |
| [lending-research](design/lending-research.md) | Borrow-fee reads |
| [short-interest-screen](design/short-interest-screen.md) | FINRA short-interest screen |

## Market and measurement

| Page | Covers |
|---|---|
| [regime-calibration](design/regime-calibration.md) | Which reds confirm stress, severity caps, the decision corpus |
| [regime-input-currency](design/regime-input-currency.md) | How a regime input reports whether it is current |
| [market-read](design/market-read.md) | Today against yesterday during the US session |
| [market-tape](design/market-tape.md) | The daily record of completed sessions |
| [option-chain-recorder](design/option-chain-recorder.md) | The daily option-chain record for held and declared names |
| [chart-history-cache](design/chart-history-cache.md) | Saved price series and their refresh rules |
| [source-health-lifetimes](design/source-health-lifetimes.md) | `data.health` fields and how long a fact may be reused |
| [account-intraday](design/account-intraday.md) | The session's net liquidation path, display only |

## After the trade

| Page | Covers |
|---|---|
| [post-trade-truth](design/post-trade-truth.md) | Statements as the authority; reconciliation of declared capital |
| [fill-quotes](design/fill-quotes.md) | The quote kept at each fill and the spread paid |
| [decision-scorecard](design/decision-scorecard.md) | Evidence per sleeve that its trades carry information |
| [forward-test-reader](design/forward-test-reader.md) | How far each forward test has filled |
| [edge-learning-review](design/edge-learning-review.md) | What Edge may and may not conclude from past trades |
| [fx-contribution](fx-contribution.md) | Currency's share of the account's change, and the Flex setup |

## Platform

| Page | Covers |
|---|---|
| [platform-settings](design/platform-settings.md) | Runtime preferences: owner, who may change which key |
| [broker-coverage](design/broker-coverage.md) | What IBKR and OpenD each supply (generated) |
| [broker-opend](design/broker-opend.md) | Reading a Futu or moomoo account; trading is not built |
| [daemon-lifetime](design/daemon-lifetime.md) | The macOS launch agent that keeps the daemon alive |
| [alert-regime-production](design/alert-regime-production.md) | From a daemon fact to an inbox row and a push |
| [incident-logging](design/incident-logging.md) | One warning per outage, not one per symptom |
| [authority-contract-cache-bloat](design/authority-contract-cache-bloat.md) | A fixed store defect and the prohibitions it left |
| [localisation](design/localisation.md) | Translated site; product translation is not built |
| [documentation-ia](design/documentation-ia.md) | Rules for adding or retiring a handbook page |

## Guides

| Page | Covers |
|---|---|
| [trading-harness-development](guides/trading-harness-development.md) | From an owner decision to an enforced control |
| [tws-simulator](guides/tws-simulator.md) | The simulated TWS, `canary-sim` and `make test-sim` |
| [canary-spa-dev](guides/canary-spa-dev.md) | Changing and verifying the embedded app |
| [ibkr-third-party-reporting-application](guides/ibkr-third-party-reporting-application.md) | Ready-to-send IBKR Third-Party Services reporting listing package |
| [build-capacity](guides/build-capacity.md) | What the gates do when disk space runs low |
