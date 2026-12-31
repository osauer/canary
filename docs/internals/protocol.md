# TWS wire protocol

Updated: 2026-12-20 10:33 CET

`pkg/ibkr` is Canary's clean-room Go client for the Interactive Brokers (IBKR)
Trader Workstation (TWS) and IB Gateway TCP wire protocol. It implements only
the reads and bounded order frames Canary uses, rejecting server versions below
`124` and negotiating up to protocol `203`
([`pkg/ibkr` on pkg.go.dev](https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr),
[Go client guide](go-client.md)). Policy, authorisation, journalling and
reconciliation live in the caller (`canary daemon`).

## Order and exercise gates

- `SubmitOrder`, `PlaceOrder`, `CancelOrder` and `ExerciseOptions` compile
  wire-send bodies only under `-tags trading`; default builds return
  `ErrTradingDisabled` before writing a frame.
- `SubmitPaperOrder`, `PlacePaperOrder` and `CancelPaperOrder` ship in all
  builds, sending only when the broker-advertised account list contains only
  paper accounts including the `PaperOrderGate` target (transport evidence, not
  submit authority). Non-transmitting WhatIf previews also ship in all builds.
- Option exercises share the daemon's gated write path ([Architecture](architecture.md),
  [Trading policy](../understand/policy.md)), binding 5-minute preview tokens to
  account, mode, endpoint, client ID, opportunity key/revision, underlying and
  portfolio generation.
- `reqAllOpenOrders` returns API-created orders only; because manual TWS orders
  can consume exit capacity unseen, the daemon evaluates sell-side exits under
  worst-case exposure.
- Base currency is established from a single completed session account summary
  (explicit currency tag or uniform aggregate suffix; `$LEDGER:ALL` and
  `ExchangeRate=1` are ignored) and bound into preview tokens (invalidated on
  reconnect).

## Capability coverage

| Capability | Entry point | Build / notes |
|---|---|---|
| Account summary | `Connector.RequestAccountSummary`, `Connection.GetAccountSummary` | All builds |
| Positions & receipt | `Connector.CachedPositions`, `CachedPositionsWithHealth` | All builds (`PortfolioStreamHealth` below) |
| Snapshot & streaming quotes | `Connector.FetchMarketSnapshot`, `SubscribeMarketData`, `MarketDataSnapshot` | Generic ticks `100, 101, 104, 106, 165, 221, 233, 236` |
| Contract details | `Connector.FetchContractDetails` | All builds |
| Option chains & Greeks | `Connector.FetchOptionExpiries`, `FetchOptionExpiryStrikes`, `OptionGreeks`, `OptionIV` | All builds |
| Historical daily bars & fee rates | `Connector.FetchHistoricalDailyBars`, `FetchHistoricalDailyFeeRates` | All builds |
| Market-data type switch | `Connector.SetMarketDataType` | All builds |
| Raw order place/cancel & option exercise | `Connector.{SubmitOrder,CancelOrder,ExerciseOptions}`, `Connection.{PlaceOrder,CancelOrder,ExerciseOptions}` | `-tags trading` only |
| Paper-gated place/cancel & WhatIf preview | `Connector.{SubmitPaperOrder,CancelPaperOrder,PreviewOrderWhatIf}` (and `Connection.*`) | All builds |
| Open-order snapshot | `Connector.SnapshotOpenOrders`, `Connection.RequestAllOpenOrders` | All builds (API orders only) |
| Executions | `Connector.FetchExecutions`, `FetchExecutionsFiltered` | All builds (`LastNDays` requires server >= `200`) |
| Daily P&L | `Connector.SubscribeAccountPnL`, `SubscribePositionDailyPnL` | All builds |
| API config probe | `Connector.ReadAPIConfig` | Separate transient protocol-`219` socket |
| Wall Street Horizon earnings | `Connector.FetchWSHEarnings` | Requires IBKR WSH subscription |
| Real-time bars, market depth, fundamentals, news bulletins, FA, IV/price calculators | None | Not implemented |

`CachedPositionsWithHealth` marks a portfolio download complete only after
`accountDownloadEnd` arrives and summed base-currency absolute market values
reach >= 95% of that stream's `GrossPositionValue`, preventing premature TWS
end markers from publishing partial books. Incomplete generations stay
`unprimed` until late rows or resubscription complete them (or complete on the
end marker alone when gross value is zero or a held currency lacks FX).

## Semantic fingerprints and market events

Decision snapshots attach `{"version": "...", "key": "sha256:..."}` hashing
classified state (invariant to timestamps, raw prices within a band, prose and
key order) for alert deduplication:

| RPC method | Version | Hashed state |
|---|---|---|
| `regime.snapshot` | `regime-fp-v2` | Row bands/statuses, cluster counts, lifecycle stage/severity/readiness, warning/failure codes, source-health buckets (`lifecycle.fingerprint` moves only on stage transitions). |
| `market_events.snapshot` | `market-events-fp-v3` | Symbols, flag IDs/statuses, source-health buckets and borrow-fee coverage identity. |
| `stress.snapshot` | `stress-fp-v2` | Policy, action, market confirmation, portfolio fit, input health, severity, drivers and upstream account/positions/regime/event fingerprints. |
| `rules.snapshot` | `rulebook-fp-v8` | Active rulebook model and thresholds (`policy_fingerprint` on transitions, independent of verdicts). |

`market_events.snapshot` emits `borrow_inventory_tight`, `borrow_fee_extreme`
(>= 50% annualised from fresh IBKR short-stock FTP data only),
`reg_sho_threshold` (Nasdaq list only), `luld_pause` and
`halt_regulatory_or_news` (`status`: `active` or `recent`, separate from
`source_health[]` `refresh_state`/`next_attempt`/`last_failure`; missing data
stays `null`). When a due FTP refresh fails, historical TWS `FEE_RATE` is
queried solely for currently held short stocks and surfaced in
`borrow_fee_coverage[]` as `portfolio_only` (`scale_status=unverified`,
`policy_eligible=false`), never setting or clearing flags.
