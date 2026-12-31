# Architecture

Updated: 2026-12-30 10:55 CET

`canary` runs locally against one Interactive Brokers (IBKR) Trader Workstation
(TWS) or IB Gateway session (or Futu's OpenD under `[broker] kind = "opend"`).

> The daemon owns every broker socket and all runtime state: observed snapshots,
> schedulers, durable authority and policy evaluation. The CLI, Model Context
> Protocol (MCP) server, paired app and Go client are stateless adapters over
> typed RPC contracts (setup, self-update and process control run in the CLI
> directly).

## System overview

[![Canary runtime architecture](../../site/diagrams/system-architecture.svg)](../../site/diagrams/system-architecture.svg)

All local modes ship in one `canary` binary (`cmd/canary`):

| Process | Lifetime | Responsibility |
|---|---|---|
| CLI (`canary`) | Per invocation | Validates flags, calls the daemon over Unix socket, renders text or JSON. |
| `canary daemon` | On demand or `launchd` service | Owns broker connections, `daemon.db`, views, schedulers, external feeds, policy evaluation, proposals, opportunities and reconciliation. |
| `canary mcp` | Stdio child of each MCP host | Translates MCP JSON-RPC 2.0 tool calls into daemon RPCs (no resources, no order-transmission tools; `canary_staging_order` writes untransmitted TWS drafts). |
| `canary app` | Standalone HTTP server | Serves the embedded progressive web app (PWA), pairing, device auth, live snapshot/quote streams, `/api/events` SSE, optional outbound relay and VAPID Web Push. |
| Paired PWA | Browser / Home Screen | Renders authenticated snapshots using device-stored credentials. |
| TWS / IB Gateway / OpenD | External broker process | Terminates the broker API socket and holds the brokerage login. |

- One daemon serves all local surfaces over one Unix socket (enforced by a
  socket-directory lock plus a startup reservation lock serialising starts and
  restarts). Missing sockets autostart the daemon unless `canary stop` recorded
  stop intent (cleared only by `canary restart`), and the daemon exits after 15
  idle minutes (`[daemon].idle_timeout`), preserving `daemon.db`.
- Against IBKR, the daemon maintains a primary socket, a dedicated client-ID
  socket for S&P 500 breadth history pacing, and a transient third connection
  reading gateway API settings once per session.

## Code ownership layers

| Package | Owns | Boundary |
|---|---|---|
| `pkg/ibkr` | Clean-room TWS TCP wire client: framing, request IDs, contract resolution, order wire. | Zero policy or state. |
| `pkg/futu` | Clean-room read-only OpenD TCP client. | Zero write methods. |
| `internal/broker` | Broker-neutral read interfaces (`ibkr` and `opend` adapters). | No `internal/rpc` imports, state or writes. |
| `internal/daemon` | Runtime authority: connectors, feeds, views, schedulers, `daemon.db` (`corestore`), Flex, reconciliation, order path. | Never bypassed for broker or state access. |
| `internal/daemon/...` | Single-responsibility daemon subpackages ([below](#parts-of-the-daemon)); CLI also calls `policyfiles` offline. | Never import `internal/daemon`, open sockets or send orders. |
| `internal/rpc` | Method names and typed request/response structs shared across daemon and adapters. | Pure types; zero I/O. |
| `internal/risk` | Thresholds, fingerprints, option math, rulebook, risk policy and `[order_limits]`. | Pure evaluation; zero I/O or broker state. |
| `internal/{regime,stress,edge,mandate,core,register,strategy,setups,scorecard,financing,regimerows}` | Pure domain evaluators (regime voting, stress, Edge replay, mandate budget, strategies, option grouping, setups, scorecard, lending, row formatting). | Zero I/O; evaluated only inside the daemon (enforced by static tests). |
| `internal/{flexstmt,ibkrledger,macrosource,marketcal,breadth/spx,chainrec}` | Input parsers and calculators (Flex XML, Web API ledger, macro feeds, calendars, breadth, option-chain recorder). | Zero policy decisions. |
| `internal/cli`, `internal/mcp`, `internal/app` (`internal/app/web`) | Terminal, stdio MCP and HyperServe HTTP/PWA adapters (`packaging/cloudflare/remote-relay` forwards framed HTTP/SSE without holding auth or broker secrets). | Never hold broker state or re-evaluate risk; MCP exposes no order transmission, policy writes or streams. |
| `internal/{config,dial,discover,update,procinfo,feedback,redact,publichttp,loglevel,logrotate,logepisode,xdgcache,productidentity,wording}` | Operator TOML, socket dialer/autostart/locks, port discovery, self-update, redaction, public HTTP, logging, XDG helpers, wording. | Zero broker or runtime state. |
| `pkg/canary`, `pkg/canaryrpc`, `pkg/canarytest` | Public Go daemon client (`github.com/osauer/canary/v5/pkg/canary`), shared wire types and temporary-socket fake daemon. | Zero client-side policy authority; daemon re-verifies every call. |

### Parts of the daemon

Single-responsibility subpackages under `internal/daemon`:

| Part | Responsibility |
|---|---|
| `accountday` | Intraday account valuation, closing P&L and P&L feed health. |
| `alertshadow` | Alert episode tracking. |
| `bondfacts`, `bondline`, `bondsource` | Held bond/bill valuation and rate risk; broker listing metadata and quotes; TreasuryDirect, German Finance Agency, ECB and OpenFIGI feeds. |
| `bookdelta` | Base-currency dollar delta and delta-reducing exit check. |
| `briefrows`, `briefview` | Brief row scoring/ranking and prose rendering. |
| `cashinterest`, `cashplan`, `leveling` | Statement cash/borrow rates; cash-sweep bill plan; borrowed-currency FX repayment plan. |
| `charthistory`, `closeseries`, `dailybars`, `decisioncloses` | Stored instrument chart bars; decision daily closes and refresh schedules; bar-derived metrics; Edge horizon closes. |
| `corestore`, `coreupgrade`, `stateio` | `daemon.db` schema, transactions, backups and recovery; schema migrations; persistence scope helpers. |
| `datahealth`, `worklist` | Upstream source health verdicts; hourly write/resource counters and daily summaries. |
| `earnings`, `shortinterest`, `marketevents`, `lendingmarket` | Earnings dates/evidence; FINRA short interest; borrow/Reg SHO/halt flags; lending-screen market context. |
| `edgeview`, `fillquotes` | Edge response assembly; fill-time spread quotes and execution coverage. |
| `flexfetch`, `flexstatements`, `fxcontrib`, `fxrates` | Serialised Flex Web Service client; statement schedules/validation/views; 365-day FX attribution backfill; ledger/quote FX rate resolution. |
| `gammastore`, `gammazero` | Zero-gamma persistence and settlement math; scheduled chain compute and served snapshots. |
| `holdings`, `quotes`, `ibkrpoll`, `marketlines` | Base-currency positions, aggregates and stop coverage; quote cache/quality; budgeted connector polling and error decoding; shared market-data line leases. |
| `mandatebook`, `mandatecut`, `premiumbudget`, `reduction` | Mandate loss measure (live and post-trade); forced-reduction sizing; option premium budget trims; owner percentage-reduction sizing. |
| `marketread`, `markettape` | Intraday US session snapshot and tags; completed-session daily market tape archive. |
| `optionchain`, `optionexit`, `optionroll` | Budgeted live chain/expiry queries; option grouping, protection classification and exit/exercise routing; held long-option debit-roll contract/effect rules. |
| `orderbook`, `orderprice` | Append-only order journal and state fold; venue price grids and trailing-stop distance/risk math. |
| `policyedit`, `policyfiles`, `settingsdoc` | Desk-signed policy edits; TOML policy templates, migrations, effective views and plausibility checks; versioned runtime settings. |
| `proposallog`, `proposalrow` | Proposal/opportunity lifecycle, outcome marks and linked fills; per-contract proposal row construction, blockers and deduplication. |
| `reconcile`, `riskcapital` | Flex-vs-ledger capital reconciliation; risk-capital facts, drawdown latch and cadence counters. |
| `regimecore`, `regimequality` | Regime indicator ingestion, scoring and snapshots; staleness/gap wording. |
| `rulefacts`, `ruleresult` | Rulebook portfolio/account inputs; order-draft and single-symbol rulebook verdicts. |
| `setuprecord`, `strategymonth` | Watchlist 5-minute setup bar coverage and entry markouts; monthly register-strategy decision state. |

Unshipped test binaries: `cmd/canary-sim` (daemon over `pkg/ibkr/twssim`),
`internal/cmd/opend-sim` (synthetic OpenD) and `internal/cmd/wire-assert`
(smoke wire-log assertions).

## Broker-write path and broker seam

Only `-tags trading` compiles order-transmission handlers (default builds return
`ErrTradingDisabled`; untransmitted TWS draft staging ships in both builds, see
[Staged orders](../operate/orders.md#staged-orders)). In trading builds:
1. Preview runs non-transmitting IBKR WhatIf and mints a signed token bound to
   account, mode, endpoint and client ID.
2. Submit re-verifies trading readiness, account/mode pins, `trading.freeze`
   (cancels exempt), `[order_limits]` and request origin (plus paired-device
   standing authority for pre-authorised/Desk sends, queue signature for queued
   sends, or single-write grant for Canary's stop-guard shrink/cancel/restore;
   [Gated orders](../operate/orders.md), [Trading policy](../understand/policy.md)).
3. One SQLite transaction binds the broker route, consumes the token, advances
   the order-ID floor and appends the pre-transmit journal event
   ([Storage](storage.md#protect-a-broker-transmission)).
4. A final pre-socket guard runs immediately before writing wire bytes.

`[broker] kind` (`"ibkr"` default, `"opend"` read-only;
[OpenD guide](../start/moomoo-opend.md)) routes neutral reads through
`internal/broker` (`nil` != `0`, explicit clocks/provenance, generation-bound
sessions). Writes and IBKR-only surfaces (tracked and ratcheted downward in
`internal/daemon/testdata/direct-ibkr-reads.txt` via `make broker-reach-check`)
use `*ibkr.Connector` directly and stay unavailable under `opend`.

## Protocols, external sources and persistence

| Hop | Transport |
|---|---|
| CLI / `canary mcp` / `canary app` -> daemon | Newline-delimited typed JSON frames (`ok`, `frame`, `stream`, `end`) over Unix socket (`canary mcp` speaks MCP JSON-RPC 2.0 on stdio to the AI host). |
| Daemon -> broker / public feeds | TWS TCP/TLS wire (`pkg/ibkr`) or OpenD TCP (`pkg/futu`); scheduled HTTPS/FTP for Flex XML, optional Web API ledger ([Settlement evidence](../operate/cash-ledger.md)), IBKR short-stock FTP, Nasdaq, project SEC earnings JSON, FRED, Cboe, Fed/Treasury, TreasuryDirect, German Finance Agency, Wikipedia S&P 500, BLS/BEA/NY Fed/ECB and OpenFIGI (exchange calendars are embedded in `internal/marketcal`). |
| Browser / phone -> `canary app` | HyperServe HTTP (`internal/app/apphttp/routes.go`; `localOnly` and `fromOwnPage` origin gates in `requestorigin.go`), `/api/events` SSE, optional outbound WebSocket relay (never sees `localOnly` routes or auth grants) and redacted VAPID Web Push. |

[![Canary state ownership and lifecycle](../../site/diagrams/data-and-persistence.svg)](../../site/diagrams/data-and-persistence.svg)

| Class | Default path | Owner and role |
|---|---|---|
| Configuration | `~/.config/ibkr/config.toml`, `policies/`, `flex-token` (`$XDG_CONFIG_HOME`) | Operator-owned pins, policy TOMLs and Flex secret. |
| Daemon authority | `~/.local/state/ibkr/daemon.db` (`$XDG_STATE_HOME`) | Exclusive SQLite authority ([Storage](storage.md)); startup validation blocks socket/broker startup on failure; imported history carries `decision_eligible=false`. |
| Statements, signer & recovery | `statements/flex-*.xml`, `order-preview-key-v2`, `daemon.db.head`, `backups/`, `legacy-sealed/` | Immutable Flex XMLs, generation-bound token signer, dual-record rollback watermark and upgrade backups (never a live read fallback). |
| App state, scratch & logs | `~/.local/state/ibkr/app` (`app.lock`), `~/.cache/ibkr`, `$XDG_RUNTIME_DIR/ibkr/ibkr.sock` (or `~/.cache/ibkr/ibkr.sock`), `ibkr-{daemon,app}.log` | App grants/inbox/push ledger, update scratch, socket/locks, and 64 MiB rotated logs (`warn` default via `log_level` / `CANARY_APP_LOG_LEVEL`). |

Broker liveness requires inbound gateway frames (redialling after 10 stalled
minutes, max once/hour per connection and never under the write lock;
`[gateway] restart_time` and `maintenance_windows` only annotate outages).

## Running more than one instance

Canary never multiplexes accounts or gateways inside one daemon. Running a
second stack requires distinct `CANARY_CONFIG`, `CANARY_SOCKET`, `CANARY_LOG`,
gateway/account/client pins, and `XDG_CONFIG_HOME`, `XDG_STATE_HOME`,
`XDG_CACHE_HOME` and `XDG_RUNTIME_DIR` roots (changing `CANARY_SOCKET` alone
still collides on `daemon.db`).
