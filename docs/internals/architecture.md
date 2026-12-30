# Architecture

Updated: 2026-12-30 10:55 CET

`canary` runs on your machine and connects to one Interactive Brokers TWS or IB
Gateway session. This page maps the processes, the packages, the data flows,
who owns each piece of state, and the path an order takes. Read it before
changing daemon, risk or RPC code. One rule shapes the design:

> The daemon owns everything connected to the broker and all runtime state:
> the connection, observed state, schedulers, durable authority, and policy
> execution. Every other process adapts typed contracts for its audience and
> owns no broker state.

Setup, updates and process management are the exceptions: they run in the CLI
without a daemon call.

## System overview

[![Canary runtime architecture](../../site/diagrams/system-architecture.svg)](../../site/diagrams/system-architecture.svg)

Every local mode ships in the one `canary` binary (`cmd/canary`).

| Process | Lifetime | Responsibility |
|---|---|---|
| CLI | One command | Validates input, calls the daemon, renders text or JSON. |
| `canary daemon` | Started on demand, or a foreground service | Owns the broker connections, `daemon.db`, in-memory views, schedulers, source ingestion, policy execution, proposals, opportunities and reconciliation. |
| `canary mcp` | Child of each MCP host | Speaks MCP JSON-RPC 2.0 over stdio and turns its tools into short daemon calls. It has no resources and no tool that sends, changes or cancels an order; one tool stages an order in TWS for a person to transmit. |
| `canary app` | Its own HTTP process | Serves the embedded PWA; owns pairing, device auth and app state; keeps the live snapshot and quote streams; emits SSE; can connect to the remote relay and Web Push. |
| Paired PWA | Browser or Home Screen app | Renders authenticated snapshots and keeps device-side credentials. |
| TWS or IB Gateway | Outside this repository | Terminates the TWS API socket and holds the broker session. With `[broker] kind = "opend"`, Futu's OpenD gateway takes this place. |

- One daemon serves the CLI, every MCP process and the app over one Unix
  socket. A file lock enforces one daemon per socket directory, and a startup
  reservation lock serialises starts and restarts.
- The daemon holds a primary broker connection, a second with its own client
  ID for the S&P 500 breadth history, and a short-lived third that reads the
  gateway's API settings once per session.
- A client starts the daemon when the socket is absent, unless `canary stop`
  recorded stop intent. Only `canary restart` clears that intent, so a
  background client cannot undo your stop.
- The daemon exits after 15 idle minutes (`[daemon].idle_timeout`). `daemon.db`
  survives; in-memory views do not.

## Code ownership layers

| Package | Owns | Must not |
|---|---|---|
| `pkg/ibkr` | The clean-room TWS wire client: framing, sockets, request IDs, callbacks, contract resolution, order wire. | Decide policy. |
| `pkg/futu` | The clean-room client for Futu's OpenD gateway. It has no write method. | Send orders. |
| `internal/broker` | Broker-neutral read interfaces: session, account, positions, quotes, bars, instruments. Adapters in `internal/broker/ibkr` and `internal/broker/opend`. | Import `internal/rpc`, hold state, or carry writes. |
| `internal/daemon` | The runtime authority: broker connectors, source clients, views, schedulers, `daemon.db` (`corestore`), Flex ingestion, reconciliation, the order path. | Be bypassed by any other package for broker or state access. |
| `internal/daemon/…` | The parts of the daemon, listed [below](#parts-of-the-daemon). None opens a connection of its own. | Import `internal/daemon`, or send an order. The daemon calls them directly; there is no forwarding layer. The CLI calls `policyfiles` too, so it can read, write and check the files without a daemon. |
| `internal/rpc` | Method names and typed request and response structs shared by daemon, CLI, app and MCP. Add a field here first, render it second. | Perform I/O. |
| `internal/risk` | Pure evaluation: thresholds, fingerprints, option math, the trading rulebook, the risk policy and its `[order_limits]`. | Perform I/O or hold broker state. |
| `internal/regime`, `internal/stress`, `internal/edge`, `internal/mandate`, `internal/core`, `internal/register`, `internal/strategy`, `internal/setups`, `internal/scorecard`, `internal/financing`, `internal/regimerows` | Pure cores: regime lifecycle and cluster voting, portfolio stress, Edge replay, the mandate's risk budget, strategy arithmetic and register, option-strategy grouping, entry setups, decision scoring, lending projections, regime row presentation. | Perform I/O. Only the daemon evaluates a verdict; every reader fetches it, and a test fails when a reader calls an evaluation function. |
| `internal/flexstmt`, `internal/ibkrledger`, `internal/macrosource`, `internal/marketcal`, `internal/breadth/spx`, `internal/chainrec` | Inputs: Flex statement parsing, the optional Web API cash ledger, public macro sources, embedded exchange calendars, breadth compute, the daily option-chain record. | Decide policy. |
| `internal/cli` | Commands, local workflows and rendering. | Hold broker policy or state. |
| `internal/mcp` | MCP tools over daemon contracts: reads, the statement setup launcher and order staging. Tool descriptions are product surface. | Expose a transmitting order, a limit or policy write, or a stream. |
| `internal/app`, `internal/app/web` | The HTTP host, device auth, app state, SSE, Web Push, the relay connector; the embedded no-build PWA. | Re-evaluate risk or reach the broker. |
| `packaging/cloudflare/remote-relay` | A Worker and Durable Object that forward framed HTTP and SSE. | Hold device grants, sessions, daemon access or broker credentials. |
| `internal/config`, `internal/dial`, `internal/discover`, `internal/update`, `internal/procinfo`, `internal/feedback`, `internal/redact`, `internal/publichttp`, `internal/loglevel`, `internal/logrotate`, `internal/logepisode`, `internal/xdgcache`, `internal/productidentity`, `internal/wording` | Support: operator TOML, the socket client, autostart and the daemon's instance lock, gateway discovery, self-update, process identity, the diagnostics report, the one text redactor, anonymous identity toward public sources, logging, file primitives, product naming, the spelling of words, numbers and codes. | Hold broker or runtime state. |
| `pkg/canary`, `pkg/canaryrpc`, `pkg/canarytest` | The public Go client (`github.com/osauer/canary/v5/pkg/canary`): the tool catalogue plus the methods a desk console uses to act through the daemon; `canaryrpc` holds the wire types it shares with the daemon; `canarytest` serves them on a temporary socket for a client's tests. | Evaluate policy. The daemon checks every request against its own gates. |

### Parts of the daemon

Each is a package under `internal/daemon` with one job. The
[shape rules](https://github.com/osauer/canary/blob/main/internal-docs/guides/daemon-shape.md)
say what belongs in a part and what stays in the daemon itself.

| Part | Job |
|---|---|
| `accountday` | An account's day as the broker showed it: its value through the session, the P&L at the close and the health of the P&L feed. |
| `alertshadow` | Alert episodes. |
| `bondfacts` | What a held bill or bond is worth to its holder: price, yield, rate risk and the gain since purchase. |
| `bondline` | One bill or bond as the broker lists it: identity, class, size and price conventions, hours and last quote. |
| `bondsource` | What public sources publish about bills and bonds: TreasuryDirect, the German Finance Agency, the ECB and OpenFIGI. |
| `bookdelta` | A held line's base dollar delta and the delta-reducing exit rule. |
| `briefrows` | The brief's rows, judged and ranked from the snapshots. |
| `briefview` | The brief's prose. |
| `cashinterest` | What a currency's cash earns and what borrowing it costs, read from the broker's statements. |
| `cashplan` | The cash sweep's plan: from each currency's cash, as the broker reports it, to the bill it should buy or sell. |
| `charthistory` | The price history of one instrument: read from the broker, kept in the store and refreshed while somebody follows it. |
| `closeseries` | The daily closes a decision is taken on: whose they are, how fresh, and when to read them again. |
| `corestore` | The store, `daemon.db`: schema, transactions, backup and recovery. |
| `coreupgrade` | The schema upgrades of `daemon.db`. |
| `dailybars` | Figures worked out from a contract's daily bars. |
| `datahealth` | How the data sources are doing: what each last delivered, whether that still holds, and the report and verdict made of it. |
| `decisioncloses` | The daily closes past decisions are judged on: which are due, read and kept. |
| `earnings` | Earnings dates, and the evidence for them. |
| `edgeview` | An Edge analysis as the reply a reader gets. |
| `fillquotes` | What the market showed at each fill: the retained quotes, what the spread cost and how far back the executions are known. |
| `flexfetch` | One request at a time to IBKR's Flex Web Service, and why one failed. |
| `flexstatements` | The broker's Flex statements: when the day's report is due, whether the query gives what Canary needs, the files and the store's view of them. |
| `fxcontrib` | The year's currency contribution and the backfill of the daily statements it lacks. |
| `fxrates` | Where a currency's rate comes from: the broker's ledger, the pair's quote where the ledger lacks one, and the last rate that was good. |
| `gammastore` | Zero-gamma storage and settlement arithmetic. |
| `gammazero` | The zero-gamma compute, its schedule and its served results. |
| `holdings` | Held positions in base currency: the rows, their totals by underlying, asset class and sector, and how much of each stock a working stop protects. |
| `ibkrpoll` | Budgeted reads of the connector's market data, and what the gateway's refusals and data-farm notices mean. |
| `lendingmarket` | One stock's row of market context for the lending screens, and the exact contract it is about. |
| `leveling` | The repayment plan for a borrowed currency: which currencies pay, how much each converts and what that saves. |
| `mandatebook` | How much the held book may lose: the book as the mandate measures it, now and with planned trades. |
| `mandatecut` | How much to sell when the book may lose too much. |
| `marketevents` | Borrow availability and fees, the threshold list and trading halts. |
| `marketlines` | The broker's market-data lines, one per instrument however many read it: their ticks, their release and their end with the session. |
| `marketread` | The US session so far: what one look at the market says of the index, its volume, VIX, the leaders and the held names, and the tags it draws. |
| `markettape` | The daily market tape: one row per completed US session, its measures, their reading and the archive. |
| `optionchain` | The live option chain a person looks at: the expiries with their volatility, or one expiry's strikes and legs, read under one ceiling of lines, and the contract that fits an add's horizon. |
| `optionexit` | What a held option is for and when it should be sold: which legs belong together, what each protects, and the exit a leg or a combination needs, by sale or by exercise. |
| `optionroll` | What makes an order a roll of a held option: its two contracts, the shape its draft must have and the position effect it is given. |
| `orderbook` | The record of orders: the journal of what was ordered and the fold that says what became of it. |
| `orderprice` | What price an order may carry: the grid the venue accepts, and for a trailing stop how far it trails, where it rests and what is then at risk. |
| `policyedit` | What a change from Desk to the policy files means: the settings in scope, what a draft loosens, the terms the owner signs and the lines the files would hold. |
| `policyfiles` | The policy files: types, parsing, templates, migration, the status they are served with, the effective view and the plausibility check. |
| `premiumbudget` | What the held options cost against the premium budget, and what to sell when it is exceeded. |
| `proposallog` | What Canary proposed and what became of it: the current proposals and opportunities, the events on each, the marks an outcome is measured by and the trades they led to. |
| `proposalrow` | What a proposal row is: how it is made from a held row, its identity, what blocks it and which of several rows for one contract stands. |
| `quotes` | What a contract trades at, how far to trust it, and the broker's answers kept while they stay usable. |
| `reconcile` | The comparison of the statements with the declared ledger and the runtime book. |
| `reduction` | What the owner's reduction of held positions sells: which lines it may touch, how much of each and the terms that are reviewed. |
| `regimecore` | The market regime: its rows as the broker and the public sources give them, their scoring, the caches behind both and what each published snapshot leaves in the store. |
| `regimequality` | What is stale or missing in a regime reading, in the words status uses. |
| `riskcapital` | Capital facts, the drawdown latch and the counts the governance reminders rest on. |
| `rulefacts` | The held book and the account as the trading rulebook measures them. |
| `ruleresult` | What an evaluated rulebook says of an order draft and of one symbol. |
| `settingsdoc` | The settings document: the preferences the owner changes while the daemon runs, each stored version of them, and what a patch may say. |
| `setuprecord` | What the setup evaluations leave behind: the session bars they read, how much of each session they covered, and the markouts of the fills that followed. |
| `shortinterest` | FINRA's short-interest publication. |
| `stateio` | Shared persistence and scope helpers. |
| `strategymonth` | One register strategy's month: its line, its decision day and window, and whether a row stands. |
| `worklist` | How much the daemon saved and spent beside what happened on the account: hourly readings of the store's own counters, and the list made of them. |

Three test tools sit beside the product binary and ship in no release:
`cmd/canary-sim` (the real daemon against the TWS simulator in
`pkg/ibkr/twssim`), `internal/cmd/opend-sim` (a synthetic OpenD) and `internal/cmd/wire-assert`
(wire-log checks for smoke tests).

## Broker-write path

Only a trading build compiles the send code. A standard build returns
`ErrTradingDisabled` before it sends an order, and in either build the MCP
server has no tool that sends, changes or cancels one. Staging is separate: it
ships in every build and writes an untransmitted line to TWS for a person to
transmit there ([order staging](../../internal-docs/design/order-staging.md)).
In a trading build an order takes these steps:

1. A preview runs the broker's WhatIf check, which creates no order, and mints
   a signed preview token bound to the account, mode, endpoint and client ID.
2. A submit redeems the token after the daemon re-checks trading status, the
   account and mode pins, the trading freeze, the order limits and the origin
   of the request.
3. One database transaction binds the exact broker route, records the spent
   token, advances the order-ID floor and appends the pre-transmit event
   ([Storage](storage.md#protect-a-broker-transmission)).
4. A last guard runs immediately before the first byte reaches the socket.

Automatic sends (a pre-authorised bucket, or a row Canary Desk sends under
the Fully armed authority) take the same path and also need the standing
authority confirmed on a paired device. A queued authorisation takes the same
path under its own signature, and the protective stop guard's shrink or
cancel of a stop Canary placed takes it under a grant for that one write, as
does putting such a stop back after the sale it made room for failed. A
cancel is the one write the trading freeze does not block; every other
blocker still applies to it. No policy can weaken these gates.
[Gated orders and the trading build](../operate/orders.md) has the user's view
and [Trading Policy](../understand/policy.md) says who decides each control.

## Broker seam

`[broker] kind` selects the broker: `ibkr`, the default, or `opend`.

- Reads go through `internal/broker`. Its rules: nil means unavailable, never
  zero; every result carries its own clock and provenance; a session binding
  from an earlier connector generation is never current.
- Writes are not on the seam. The order path calls the concrete
  `*ibkr.Connector` inside the daemon's write transaction.
- Only `internal/daemon`, its subpackages and the two adapters import a broker
  client; `gammastore`, `reconcile`, `regimecore`, `riskcapital` and `policyfiles`
  use its types, `earnings`, `gammazero`, `marketevents` and `ibkrpoll` call the
  connector the daemon hands them, and none holds a connection.
  `internal/rpc` contracts still carry IBKR identifiers such as ConIDs.
- Under `opend` the daemon dials OpenD and no IBKR port, and refuses every
  broker write. [moomoo and Futu through OpenD](../start/moomoo-opend.md) says
  what that mode serves.
- Daemon routes that still read the IBKR connector directly are not served
  under OpenD. `internal/daemon/testdata/direct-ibkr-reads.txt` lists them, and
  `make broker-reach-check` fails when the list grows.
- The small interfaces beside daemon features (for example
  `chainExpiriesConnector` in `chain.go`) are test seams in `pkg/ibkr` types,
  not broker-neutral contracts. Flex statements, the Web API cash ledger, the
  short-stock availability file and endpoint discovery have no neutral form.

## Data flows and protocols

The daemon protocol and MCP differ on purpose; only MCP is JSON-RPC 2.0.

| Flow | Protocol | Notes |
|---|---|---|
| Person to CLI | `argv`, stdin; text or JSON on stdout | |
| AI host to `canary mcp` | MCP JSON-RPC 2.0, newline-delimited, stdio | The host owns the process. |
| CLI, MCP, app to daemon | Typed newline-delimited JSON frames over a Unix socket | The envelope uses `ok`, `frame`, `stream`, `end`. |
| App to daemon | Periodic typed calls and long-lived quote streams feed one live cache; actions, reviews and settings make direct calls | The alert snapshot goes to the app's private inbox, never into the public live data. |
| Daemon to TWS or Gateway | TWS wire protocol over TCP, optionally TLS (`pkg/ibkr`) | The breadth connection has its own rate budget. Loss of the API or the broker backend stops all reads. |
| Daemon to OpenD | Futu's OpenD TCP protocol (`pkg/futu`), in place of the TWS connection | Reads only. |
| Browser to app | Public static assets and pairing, then authenticated JSON and `/api/events` SSE | Creating a pairing session is loopback-only. |
| PWA to relay to app | HTTPS in; the app holds an authenticated outbound WebSocket | Optional. The app enforces the forwarded-path allowlist. |
| App to push service | VAPID Web Push | Payloads are redacted. The relay is not on this path. |
| Daemon to public sources | Scheduled HTTPS or FTP | Stale and unknown stay explicit in typed results. |

## Broker and external data sources

| Source | Data |
|---|---|
| TWS or Gateway socket | Account, positions, quotes, option chains with Greeks and open interest, historical bars, order lifecycle, shortable shares, WhatIf, and Wall Street Horizon earnings where subscribed. |
| OpenD, under `[broker] kind = "opend"` | Account, positions, quotes and bars of a Futu or moomoo account. No orders. |
| IBKR Flex Web Service | Flex XML statements: broker truth for reconciliation, Edge and reporting. |
| IBKR Web API cash ledger (optional) | Per-currency cash and settled balances from an already authenticated session. It starts no session and sends no order; see [Settlement evidence](../operate/cash-ledger.md). |
| IBKR short-stock availability (FTP) | Borrow availability and fee rates. |
| Nasdaq | An earnings-date input, Reg SHO threshold list, trade halts and LULD pauses. |
| Project website | Past earnings releases of every NYSE and Nasdaq company (`data/earnings-releases.v1.json`), one file a day while a held name has no published date. `internal/cmd/earnings-list` builds it from SEC filings in the site's deploy workflow; the daemon keeps the last accepted copy in its cache directory. |
| FRED, Cboe, Federal Reserve, US Treasury | Regime and rates series. Cboe's VIX3M close also checks the broker's reading. |
| TreasuryDirect, German Finance Agency | Bill listings and issuer evidence for the cash sweep. Requests carry no account data. |
| Wikipedia S&P 500 list | Breadth membership and sectors, over an embedded baseline. |
| BLS, BEA, Federal Reserve, New York Fed, ECB | Economic dates and official publications, served as `macro.snapshot`. |
| Exchange calendars | Embedded tables in `internal/marketcal`. A date outside coverage reads unknown; there is no network call. |

- Adapters render the daemon's typed snapshots. They never refetch a source or
  rebuild a verdict from it.
- A source's last good response, last failure and retry state live in
  `daemon.db`, so a restart cannot erase a failed read.
- Broker market-data entitlements are never persisted. A read reports the
  observed data type, quality and freshness.

## Data and persistence

[![Canary state ownership and lifecycle](../../site/diagrams/data-and-persistence.svg)](../../site/diagrams/data-and-persistence.svg)

Configuration belongs to you. Daemon state and app state are separate
authorities. `daemon.db` is the daemon's only live authority; it never falls
back to a file. [Storage](storage.md) covers the schema, durability, upgrades
and recovery.

| Class | Default location | Owner and contents |
|---|---|---|
| Configuration | `~/.config/ibkr/config.toml` and `policies/` beside it (`$XDG_CONFIG_HOME`) | You. Gateway, account and client pins, daemon and trading settings, the risk policy, the `flex-token` secret. Daemon start writes a missing policy file from its template and adds missing keys after a backup; it changes no written value except `policy_version`. The risk policy has no capital default. |
| Daemon authority | `~/.local/state/ibkr/daemon.db` (`$XDG_STATE_HOME`) | The daemon. Settings, risk-capital and governance state, the last-good Regime result, alert episodes, trading readiness, orders, spent tokens, proposals, opportunities, events, observations, statement views. Not safe to delete. |
| Broker evidence | `statements/flex-*.xml` in the state directory | Immutable Flex statements. The database holds views, not a replacement. |
| Recovery material | `backups/`, `legacy-sealed/`, `daemon.db.head` in the state directory | Verified backups, sealed artifacts from the move to SQLite, and the rollback watermark. Never a read fallback. |
| Signer key | `order-preview-key-v2` in the state directory | Signs preview tokens; bound to the database's authority generation. |
| App state | `~/.local/state/ibkr/app` | The app. Device grants, push subscriptions, the alert inbox and delivery ledger, relay credentials. `app.lock` allows one app per directory. |
| Scratch | `~/.cache/ibkr` (`$XDG_CACHE_HOME`) | Updater and transport scratch. Never business state. |
| Socket and logs | `$XDG_RUNTIME_DIR/ibkr/ibkr.sock`, else `~/.cache/ibkr/ibkr.sock`; `ibkr-daemon.log` in the state directory | The socket, its lock and PID file, the rotated logs. |
| Browser and relay state | Cookies, IndexedDB, `localStorage`; a Cloudflare Durable Object | The session, device key and preferences; the relay's connector token. |

- Startup validation finishes before the socket is served or a broker
  connection starts, and a database that fails it keeps the daemon stopped.
- Imported historical measurements are stored with `decision_eligible=false`
  and never seed a current verdict.
- The Regime result is one immutable last-good document; a clock behind its
  last commit cannot publish a refresh or relax the rulebook. The
  [regime contract](regime-dashboard.md) has the rules.
- The daemon owns alert episodes and their source coverage. The app owns
  delivery: the inbox, the unread cursor, the attempt ledger and the
  dispatcher. A condition already active when a source is first observed is
  shown but never pushed.

## Running more than one instance

Nothing multiplexes daemons, gateways or accounts. An isolated stack needs its
own config, socket and log, its own gateway, account and client pins, and its
own XDG state, cache and data roots. Most durable paths derive from XDG, not
from the socket, so changing only `CANARY_SOCKET` does not isolate
persistence.

## HTTP app and remote access

The app is the only HTTP process; the daemon listens on the Unix socket and
MCP speaks stdio. It serves through HyperServe
(`github.com/osauer/hyperserve/v2`), with routes registered in
`internal/app/apphttp/routes.go`: static assets, pairing and auth, the
authenticated API, and the `/api/events` stream. Handlers read app stores, the
live snapshot or typed daemon calls and decide no policy. The two gates in
`requestorigin.go` decide which requests a browser page may cause: `localOnly`
for control from this machine, `fromOwnPage` for every other route that changes
state. With remote access on, pairing, auth, session validation and the
forwarding allowlist stay on the local machine; the relay carries transport
state only and refuses to forward the routes behind `localOnly`.

## Observability

There is no metrics stack and no tracing: text logs, one health report, typed
database evidence. [Sensors](../understand/sensors.md) covers the health each
source reports.

- The daemon logs to `ibkr-daemon.log`, the app to `ibkr-app.log`, at `warn`
  by default (`log_level`, `CANARY_APP_LOG_LEVEL`). A log rotates past 64 MiB
  and keeps one older generation.
- `canary status` renders `status.health` and ends in one verdict: ready,
  attention, offline or starting.
- A broker session counts as alive only while the gateway answers: received
  frames keep the heartbeat, never a successful send. After ten stalled
  minutes the daemon redials, at most once an hour per connection and never
  while a broker write holds the write lock.
- `[gateway] restart_time` and `maintenance_windows` only annotate outages;
  they never change the verdict or grant trading permission. Canary never
  writes gateway settings.
