# Fill quotes and the execution cost report

The daemon keeps the quote at every order event and fill, finds executions
Canary did not place, and reports the spread paid. This page is for anyone
changing that capture or reading its numbers. State at 2026-12-06 10:05 CET:
built. Code: `internal/daemon/fill_quotes.go`, `pkg/ibkr/executions.go`,
`internal/rpc/reporting_costs.go`.

```
canary reporting costs [--month YYYY-MM] [--json]
```

The same read is RPC `reporting.costs` and MCP `canary_reporting_costs`.

## Contract

- Preview and send events carry the preview's exact-contract quote in the
  journal field `quote`. The send path makes no broker read.
- Each fill gets one fresh exact-contract quote, read off the callback path by
  a worker within 4 s, with the gap to the execution time and the FX rate to
  base. It is stored once per `exec_id` in daemon.db (`observations`, scope
  `fill-quotes`, kind `fill_quote`).
- A quote that cannot be read is stored as `unavailable` with its reason. The
  fill is retained either way. Nothing is back-dated.
- Capture changes no gate, token or journaling of the order path.
- Every 60 s the daemon asks the broker for the day's executions. Answers go
  to the asking request and never to the order lifecycle handlers, so the poll
  cannot create journal rows.
- The first poll of each broker session also asks for the last seven days, the
  most TWS answered on 2026-11-04. Executions found this way are stored with
  `seen: backfill` and no quote: they count in the record, never in a cost.
- An execution with Canary's client id is source `canary`; any other is source
  `broker`.
- Visibility is proven, not assumed. `observation.visibility` reads
  `all_clients` once an execution from another client id has been seen for the
  same account, mode and client id; otherwise `own_orders_unproven`.
  `canary status` shows the same verdict in its `Executions` row.
- Canary never changes TWS configuration. The setting that widens visibility
  is TWS Global Configuration → API → Settings → Master API client ID, and it
  is the owner's to set.
- Half-spread paid is (fill − mid) × side sign × quantity × multiplier, with
  BUY +1 and SELL −1; positive is cost. The multiplier is 1 for stocks and
  currency pairs, the contract's for options and futures, and 0.01 for bonds.
  An option without a multiplier is unknown.
- A fill without an FX rate shows its cost in the contract currency only and
  is counted as `unconverted`. Coverage is fills with a usable two-sided quote
  over all fills.
- The report names no account. Disabling trading never removes retained fills.

## Lookup for the scorecard

`(*Server).FillQuoteByExecID` and `(*Server).FillQuoteNear` serve the retained
record to the scorecard ([decision-scorecard.md](decision-scorecard.md)).
`no_fill_quote` remains only for fills before 2026-10-18.

## Open

- If the owner sets the Master API client ID, live `execDetails` for orders
  Canary did not place reach the lifecycle handler, which journals unmatched
  executions as orphan `status-updated` rows. That pass-through is unchanged
  and should be decided before the setting is flipped.
- Whether a non-master client receives other clients' executions is known only
  once one is seen.

## What it cannot know

- A quote read seconds after a fill is not the quote at the fill. The gap is
  on every row.
- The quote is IBKR's displayed top of book, not the venue book the fill hit.
  Half-spread against mid measures spread cost, not implementation shortfall.
- Commissions are not in this report; the daemon ignores commission reports.
- Fills older than the seven-day backfill at first capture have no record.
