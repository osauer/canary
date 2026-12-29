# Futu OpenD as a second broker

Canary can read a Futu or moomoo account beside an IBKR one. It does this
through OpenD, Futu's local gateway. The read path ships as experimental, and
no order can leave through OpenD.

This page sets out how a daemon is tied to one broker, how broker-neutral
reads are kept apart from IBKR's, what the Futu client refuses, and how
trading on OpenD is designed but not built. The code is in `internal/broker`
(the read seam: broker-neutral read types and interfaces), `pkg/futu` (the
OpenD client) and the daemon's OpenD paths. The generated
[broker-coverage.md](broker-coverage.md) shows what each capability does on
each broker. The user page is
[moomoo-opend.md](../../docs/start/moomoo-opend.md).

## One broker per daemon

A daemon talks to one broker. `[broker] kind` picks it at start: `ibkr`, the
default, or `opend`. The daemon then holds that one broker and one order path.

Two brokers need two daemons. Each has its own config file, socket, `HOME` and
XDG roots. The socket alone isolates nothing, because most durable paths and
the four policy files follow the XDG roots.

Every client of a second daemon must carry that daemon's environment. A CLI
call that finds no socket starts a daemon with no flags, which means the
operator's IBKR configuration.

The `ibkr` socket, lock and state namespace stays under both kinds.

Under `opend`, the daemon never opens the IBKR API socket and never dials an
IBKR host. The broker kind is what gates this, not a nil connector: a
reconnect probes the four IBKR ports before any connector exists.

The daemon owns the session, the observed state and every write gate:

- Broker writes stay behind the agent-origin gated CLI, with an explicit
  instruction for that transaction in the current turn.
- Nothing here adds a write path, an MCP write tool or an app route.
- The preview token is never submit eligibility.
- `[trading].mode` is the owner's declaration. Before a write it is checked
  against the environment the broker reports.
- Broker free text (`retMsg`) is quoted and never decides anything.
- `HealthResult.Broker` is stable. Desk (the owner's separate console) uses
  it as the route of each order.

## The read seam and state scope

`internal/broker` is the read seam. It holds broker-neutral types and read
interfaces. It has no I/O, policy or state, and it imports none of `pkg/ibkr`,
`pkg/futu` or `internal/rpc`. Each broker has an adapter:
`internal/broker/ibkr` and `internal/broker/opend`.

The seam covers reads only. An OpenD order path gets its own narrow write
interface beside `brokerWriteTransactionBinding`.

Nil means unavailable, never zero. Every
result carries `as_of`, its data type and source health.

A session binding is `{Kind, Generation, Epoch}`. The generation counts
connectors, because an epoch repeats across a rebuild. A zero binding is never
current.

The IBKR path changes no behaviour. `pkg/ibkr` and the IBKR goldens (the
stored expected outputs the tests compare against) stay byte-identical,
except the broker leg of `Capabilities`.

Some routes still reach the IBKR connector outside the seam. They are held in
check like this:

- Each one is listed in `internal/daemon/testdata/direct-ibkr-reads.txt`. The
  list only shrinks.
- A listed route is not served on OpenD unless
  `TestDirectIBKRReadsAreNotServedOnOpenD` names it a dual path.
- `make broker-reach-check` fails both ways.
  The comment of `tools/brokerreach` says what it can and cannot see.
- No new process-wide broker switch (`s.opend != nil`) is added.

Scoped state is keyed by `brokerStateScope{Kind, Account, Mode}`. The key
rules leave IBKR's stored bytes as they were:

- The zero kind means `ibkr` and is never written. So every IBKR key,
  fingerprint and signed term keeps its bytes.
- A non-IBKR kind goes inside the account field, never before a family prefix,
  because readers parse by prefix.
- Bodies and typed terms carry an `omitempty` `broker` field.
- The helpers serve any kind other than `ibkr`.
- `TestIBKRScopeBytesAreUnchanged` pins the IBKR bytes. It also fails if one
  account under two kinds gives the same bytes.

## `pkg/futu` and the account pin

`pkg/futu` is a clean-room client of OpenD's TCP protocol. No protobuf type
leaves the package.

- There is no encryption. An OpenD with an RSA key refuses, and loopback is
  the trust boundary.
- The SHA-1 of every inbound frame is checked. A mismatch drops the session.
- Received frames keep the session alive; sends never do.
- A server below `MinServerVersion` (`pkg/futu/session.go`) is refused.

Canary refuses requests over the pacing limits locally, from the one table in
`pkg/futu/limits.go`. Each number there carries its source and the date it was
read. The table bounds Canary's own spend. Quotas across the whole of OpenD
are learned from OpenD's answers. Quote budgeting has no setting and no policy
number.

`make test-pkg` fails when statement coverage of `./pkg/futu` falls below
the 80 percent floor in the `Makefile`.

The connector is built with its account and stamps it on every trade header.
No method takes an account or an environment. `[opend] account` is optional:

- Without it, the login's one real account is used for the connector's
  whole life.
- A login with no real account, or with several, is refused, and
  `canary status` lists the accounts.
- A simulated account is used only when it is named.

`trdEnv`, OpenD's trading environment (real or simulate), is never
configured. It is read from the account list, and trade-class requests fail
with a typed error until then. If a later list drops the account or changes
its `trdEnv`, the session drops.

`paper` needs the simulate environment and `live` needs the real one. The
blockers keep their IBKR codes: `paper_endpoint_unconfirmed`,
`live_endpoint_unconfirmed` and `gateway_account_mismatch`.

A real account at a firm with no known base currency has its funds refused
(`ErrUnknownFirm`).

## Prohibitions

- Canary never holds the trading password and never sends the unlock request
  (protocol 2005). The owner unlocks trading in OpenD by hand.
- The unlock definition is never vendored. `futu-proto-check` refuses it, and
  `TestNoEncoderCanWriteTheTradeUnlock` guards it too.
- Under `opend`, write authorisation refuses every origin with
  `broker_writes_not_served`. This stays until the trading build-out removes
  it.
- `[opend] port` and `opend-sim -listen` refuse IBKR's API ports.
- `make restart-daemon` is never run for OpenD work, because it restarts the
  operator's IBKR daemon.
- `make smoke` proves nothing about OpenD. An OpenD change is proven by
  `make check` and by `scripts/opend-witness.sh` against `make opend-sim`.
- A source that only IBKR has reads `not_applicable` ("IBKR only"), never
  `stale`. A figure that rests on it is absent with its reason, not zero. The
  source's id prefix goes in `dataHealthIBKROnly`
  (`internal/daemon/broker_opend_surfaces.go`).
- An identity from another broker is refused, and so is one that disagrees
  with the contract's `con_id` or symbol. A method that takes no identity
  refuses one.
- Simulator fixtures are not conformance evidence. A capture from a real
  OpenD goes into `pkg/futu/testdata/frames/` as `opend_<case>.hex`. When the
  two disagree, the simulator side is fixed.
- The simulator reads nothing from its machine: no config, no XDG roots, and
  no clock unless it runs with `-clock now`.

These hold at every landing and every release:

- OpenD is never bundled or redistributed.
- No real market data goes into the repository, the site, fixtures, goldens or
  public output.
- There are no moomoo or Futu logos, and the not-endorsed line stays.
- Canary is not sold on this path. A non-commercial licence was cited but
  its agreement has not been found (below), so a change goes to the owner
  first.
- The user enters the transaction password in OpenD.
- Vendored definitions stay Apache-2.0, with `LICENSE` and `NOTICE` (source
  and hash).

## Identity and vendored definitions

`rpc.InstrumentID` (`internal/rpc/instrument.go`) is a broker-neutral
instrument identity, added beside the existing fields. `con_id` stays IBKR's.
OpenD rows carry only `instrument`.

A stock nets across brokers by `Symbol` together with `InstrumentID.Venue`
(`JoinKey`), never by `ID`. `quote.snapshot`, `market.history` and `add.plan`
accept an identity, and the dispatcher rewrites it to plain contract fields.

OpenD's protocol definitions are vendored byte-identical under
`pkg/futu/internal/pb/proto/`, and the generated Go is committed.
`make futu-proto-check` checks the definitions against
`pkg/futu/internal/pb/MANIFEST`. It cannot prove that the generated code came
from them; only a regeneration does. A regeneration runs
`make futu-proto-regen` and is named in the commit body. The CI job
`futu-proto` regenerates with a checksum-pinned `protoc`, and that job is
pinned in the release CI contract.

## Trading on OpenD: designed, not built

This section is the only copy of the design. Trading on OpenD waits for the
owner's decision and a paper account. It is proven on the simulator first.
A few pieces exist already: `ErrTradingDisabled`, the two protocol ids in
`pkg/futu/limits.go`, and `Connector.MaxQuantities`, which nothing calls yet.

- **Switch and paper proof.** These work as TWS order control does
  ([platform-settings.md](platform-settings.md)). The switch is
  `trading.opend.enabled`. It is class `safety`, changed at a human terminal
  only and off by default, and it advances the trading-control generation.
  Beside it the daemon keeps `trading.opend.paper_proven_at`, which is
  read-only. The daemon writes it once, when a paper order request ends
  confirmed or pending. A real account accepts a write only with both.
- **Write binding.** At authorisation it captures the connector generation,
  `connID` and the scope. It checks all three again right before broker I/O.
- **The lock gates nothing.** The lock here is OpenD's trading lock, which
  the owner unlocks by hand. OpenD has no lock read and no unlock event.
  OpenD's refusal is the typed outcome `broker_locked`, with `retMsg` quoted
  and the advice "unlock trading in OpenD, then preview and place again".
  Until its `errCode` is known, it reads "OpenD refused: <retMsg>". Canary
  keeps only a surface observation from OpenD's answers, in a
  `Trading unlock` status row.
- **Preview.** The broker leg of a preview is `Trd_GetMaxTrdQtys`. It is
  `accepted` within the side's maximum, `rejected` above it and `unavailable`
  when refused. Unavailable is never a pass. `RequiredForSubmit` stays true.
- **Wire.** `Trd_PlaceOrder` and `Trd_ModifyOrder` sit behind the `trading`
  tag. Without the tag, they return `ErrTradingDisabled` before a frame. Their
  tagged tests get a `test-pkg` line outside `TRADING_PKG_TESTS`, so
  `trading-package-scope-check` stays exact. Every order request carries
  `Common.PacketID`.
- **Before the first write.** These change first:
  - Readers that take the mode by the IBKR rule (`fillquotes`) and scopes
    without a kind (`proposal_prepared.go`) go through the scope constructor.
  - `orderJournalRouteIdentity` gains the kind.
  - `broker` joins the signed-term allowlists of Desk and the companion for
    `rpc.QueuedAuthTerms`.
  - An implied FX rate stops being sizing authority at each reader: position
    base values, the rulebook, the mandate and reduction measures,
    `add.plan`, `portfolio.plan` and protection proposals.

Also not built: portfolio allocation on OpenD; the remaining seam moves
(technical analysis, market tape, the quotes and positions handlers, and order
sending last); and Edge, statement reporting and reconciliation under OpenD.

## Owner decisions

The owner has settled these:

- Futu OpenD is the second broker.
- Each broker has its own daemon, and Desk does the aggregation and routing.
  The route is a term of every Desk order. A measure across books waits for a
  real Futu book.
- Two daemons run side by side with separate state. One account under two
  kinds never gives the same key bytes.
- `google.golang.org/protobuf` is accepted as a direct dependency, with CI's
  checksum-pinned `protoc`.
- The additive instrument identity is accepted.
- A lost OpenD session names OpenD.
- Holdings that are not stocks are listed apart, at OpenD's value, and the
  book reads incomplete.
- Experimental moomoo ships from v3.35.0.
- Each row of what OpenD supplies is settled before a capability is built on
  it.
- The regime runs on OpenD. A missing input is named in the reader's words.
- Capabilities move behind the seam one per checkpoint, cheapest first, with
  order sending last. A capability that needs data OpenD lacks stays refused
  and names the gap.
- One process serves one broker, with its own store, rules and mandate. No
  process merges books. The view across accounts is Desk's, and the Canary CLI
  never shows a sum.

Still waiting for the owner:

- Trading on OpenD.
- Whether the OpenAPI agreement permits Canary. The cited non-commercial
  licence agreement was not found.
- The source of the FX rate. An implied rate stands in; failing that, a
  holding reads not measured.
- Edge and reconciliation staying absent with the gap named. This is
  proposed, not yet accepted.
- Whether an OpenD regime may rank on fewer rows, or take VIX and USD/JPY
  publicly. VIX, USD/JPY and gamma are always missing, so by
  `RegimeCurrencyBlankFloor` it publishes under "Market state undefined — data
  incomplete".
- OpenD labels: the source count, "Not on OpenD", breadth and the stress card.
- A permanent second daemon.
- The Futu book as a sleeve or as its own mandate.
- One freeze, mode switch and device key, or two.
- History follow for OpenD rows.
- A plate-to-sector map.

Known limits:

- `market: hk` works on `quote.snapshot` only.
- An unanalysed holding shows in portfolio detail, not in Positions, and the
  rulebook does not name it.
- A streaming line has no bid or ask.
- SPY is `AMEX` in OpenD and expected as `ARCA` in IBKR, so the two would not
  join.

Proof pending: a real OpenD has had one read-only check, covering login, the
account list, quote rights, HK and US quotes and the history window.
Everything past it is unproven:

- real holdings, funds and fills;
- the implied rate;
- the funds currency across several markets, and position multipliers;
- Singapore quote rights;
- `MinServerVersion` as a floor;
- the RSA refusal;
- the IBKR path through the seam on a live Gateway.

## Running a second daemon

Use one environment for the daemon and for every CLI call. Run the worktree
binary by path, never `canary` from `PATH`:

```sh
export HOME=<dir>/home XDG_CONFIG_HOME=<dir>/config XDG_STATE_HOME=<dir>/state \
       XDG_CACHE_HOME=<dir>/cache XDG_RUNTIME_DIR=<dir>/run \
       CANARY_CONFIG=<dir>/config.toml CANARY_SOCKET=<dir>/canary.sock
# config.toml: [broker] kind = "opend"; [opend] host, port, account
bin/canary daemon --foreground --config "$CANARY_CONFIG" --socket "$CANARY_SOCKET"
```

The regression spine reintroduces selected old bugs as patches and proves
that the current tests catch them. A patch whose code only moved is carried
over by the check itself; `make regression-spine-rebase` writes it down, after
it saw the test catch the defect in its new place. A patch whose code was
rewritten is written anew by hand, and that counts as a change to a safety
test: run the spine on the previous revision first, and change the patch in
the same commit. After a landing that touches the seam, run
`make regression-spine-check` by hand on local main. It mutates HEAD.
