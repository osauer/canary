# TWS wire protocol

Updated: 2026-12-20 10:33 CET

`pkg/ibkr` is a clean-room Go client for the TWS wire protocol. It covers the
broker reads and the narrow order operations Canary uses, not every TWS API
method. It transports requests; policy, authorisation, journaling and
reconciliation belong to the caller, which in Canary is the daemon. This page
is for someone changing the wire client or reading the typed results the
daemon builds on it.

## Order and exercise gates

- `SubmitOrder`, `PlaceOrder`, `CancelOrder` and `ExerciseOptions` exist in
  every build. Only a build with `-tags trading` compiles their sending code;
  a standard build returns `ErrTradingDisabled` before it writes a frame.
- `SubmitPaperOrder`, `PlacePaperOrder` and `CancelPaperOrder` exist in both
  builds. They send only when the connection matches the paper gate and the
  broker lists nothing but paper accounts for the login, the gate's among
  them. That check is library evidence, not permission to submit.
- A WhatIf preview is available in both builds. It creates no working order
  and grants no permission to submit.
- The daemon adds its own gates on top; [Architecture](architecture.md)
  describes that order path and [Trading Policy](../understand/policy.md) the
  order limits.
- An exercise uses the same path. Its preview token expires after five minutes
  and binds the account, mode, endpoint, client ID, the opportunity's key and
  revision, the underlying contract and the portfolio generation.
- `reqAllOpenOrders` covers orders created through the API by any client. It
  cannot prove that a manual TWS order has not already used up exit capacity,
  so the daemon treats an apparent sell-side exit under worst-case exposure.
- The account's base currency is taken from one completed account-summary
  response of the exact broker session: the explicit currency tag, or one
  consistent suffix across the ordinary aggregate value tags. `$LEDGER:ALL`
  rows and `ExchangeRate=1` do not qualify. A preview token binds that value to
  the session, and a reconnect rejects the token.

## Using the package

Import `github.com/osauer/canary/v5/pkg/ibkr`, build a `Connector` with
`NewConnector`, `Start` it, and call a method from the table below; the
[package documentation](../../../pkg/ibkr/doc.go) describes the types. Use a
client ID that neither Canary nor another TWS client owns. A connection
rejects gateway server versions below 124 and negotiates up to protocol 203.

To read a running Canary instead, import
`github.com/osauer/canary/v5/pkg/canary`. It runs the read-only tool catalogue
over the daemon socket, and `pkg/canarytest` serves the same wire types on a
temporary socket for tests. Get the module at the release the daemon runs
(`go get github.com/osauer/canary/v5@vX.Y.Z`), because a daemon can refuse a
newer client. Release tags from v3.38.0 on are Go module versions (`/v4` from
v4.0.0, `/v5` from v5.0.0).

## Capability coverage

| Capability | Library entry point | State |
|---|---|---|
| Account summary | `Connector.RequestAccountSummary`, `Connection.GetAccountSummary` | ready |
| Positions and portfolio | `Connector.CachedPositions`, `CachedPositionsWithHealth` | ready |
| Snapshot quote | `Connector.FetchMarketSnapshot` | ready |
| Streaming quote, with generic ticks 100, 101, 104, 106, 165, 221, 233, 236 | `Connector.SubscribeMarketData`, `MarketDataSnapshot` | ready |
| Contract resolution | `Connector.FetchContractDetails` | ready |
| Option chains and model Greeks | `Connector.FetchOptionExpiries`, `FetchOptionExpiryStrikes`, `OptionGreeks`, `OptionIV` | ready |
| Daily historical bars | `Connector.FetchHistoricalDailyBars`, `FetchHistoricalDailyFeeRates` | ready |
| Market-data type switch | `Connector.SetMarketDataType` | ready |
| Order placement and cancel | `Connector.SubmitOrder`, `CancelOrder`; `Connection.PlaceOrder`, `CancelOrder` | `-tags trading` only |
| Paper-gated placement and cancel | `Connector.SubmitPaperOrder`, `CancelPaperOrder`; `Connection.PlacePaperOrder`, `CancelPaperOrder` | all builds |
| WhatIf preview | `Connector.PreviewOrderWhatIf`, `Connection.PreviewOrderWhatIf` | all builds |
| Option exercise and lapse | `Connector.ExerciseOptions`, `Connection.ExerciseOptions` | `-tags trading` only |
| Open-order snapshot | `Connector.SnapshotOpenOrders`, `Connection.RequestAllOpenOrders` | all builds; API-created orders only |
| Executions | `Connector.FetchExecutions`, `FetchExecutionsFiltered` | ready; the `LastNDays` filter needs server version 200 |
| Daily P&L | `Connector.SubscribeAccountPnL`, `SubscribePositionDailyPnL` | ready |
| API settings read | `Connector.ReadAPIConfig`, on a separate protocol-219 connection that closes after the read | all builds |
| Wall Street Horizon earnings dates | `Connector.FetchWSHEarnings` | ready; needs the subscription |
| Real-time bars, market depth, fundamental data, news bulletins, Financial Advisor requests, IV and option-price calculators | none | not implemented |

### Portfolio receipt

`Connector.CachedPositionsWithHealth` pairs the cached portfolio rows with a
`PortfolioStreamHealth` receipt, and the daemon reports positions as current
only for a completed receipt scoped to the account. A download completes when
`accountDownloadEnd` arrives and the rows' absolute market values, in base
currency, reach 95% of the same stream's `GrossPositionValue`, because TWS can
end a download before its book has loaded. A short generation stays
unpublished and reads `unprimed` until late rows or a resubscribe complete it.
Without a positive gross position value, or without a rate for a held
currency, the end marker alone completes the generation.

## Semantic fingerprints

Decision surfaces carry a `fingerprint` object such as
`{"version": "stress-fp-v2", "key": "sha256:..."}`. The key hashes classified
state, not the JSON response, so a monitor can use it for dedupe and
repeat-alert policy. Timestamps, raw prices, movement inside one threshold
bucket, prose and rendering order must never move the key.

| Method | Version | Identity of |
|---|---|---|
| `regime.snapshot` | `regime-fp-v2` | Bands and statuses, cluster counts, lifecycle stage, severity and readiness, warning codes, source-health buckets, typed failure codes. A nested `lifecycle.fingerprint` changes only on a lifecycle transition. |
| `market_events.snapshot` | `market-events-fp-v3` | Requested symbols, flag categories and statuses, source-health buckets, and the borrow-fee coverage identity. |
| `stress.snapshot` | `stress-fp-v2` | Policy, action, market confirmation, portfolio fit, input health, severity, drivers, and the account, positions, regime and market-event source fingerprints. |
| `rules.snapshot` | `rulebook-fp-v8` | The active rulebook model, not its verdicts: it changes when a rule or threshold changes. Each journaled transition records it as `policy_fingerprint`. |

## Market events

`market_events.snapshot` returns flags for the named symbols or, with none
named, for held stock and ETF underlyings. The flag `id` is one of
`borrow_inventory_tight`, `borrow_fee_extreme`, `reg_sho_threshold`,
`luld_pause` or `halt_regulatory_or_news`.

- A flag's `status` describes the event (`active`, `recent`). Source freshness
  is separate, in `source_health[]`; a consumer reads its typed
  `refresh_state`, `next_attempt` and `last_failure` and never parses `notes`.
- Flags are context and safety gates, never permission to trade. An active
  halt or LULD pause can block a proposal's preview and submit. Borrow flags
  change only an existing buy-to-cover reduction of a short.
- `borrow_fee_extreme` fires at 50% annualised or more, and only from IBKR's
  short-stock availability FTP file. A stale copy neither raises nor clears it.
- When a due FTP refresh fails, the daemon may request historical `FEE_RATE`
  for exact stock contracts currently held short, and for no other name. The
  result appears in `borrow_fee_coverage[]` as `portfolio_only` with
  `scale_status=unverified` and `policy_eligible=false`: its numeric scale is
  not confirmed, so it cannot raise or clear the flag.
- Missing, unentitled or malformed evidence stays null. It never becomes zero.
- Reg SHO uses Nasdaq's threshold list, so a name listed elsewhere is outside
  coverage. Halt and LULD context comes from Nasdaq trade-halt data.
