# Futu OpenD as a second broker

This is the contract for reading a Futu or moomoo account through OpenD, Futu's
local gateway, beside IBKR. It is for anyone who changes `internal/broker`,
`pkg/futu`, the daemon's OpenD paths or the order path that will follow. State
on 2026-12-06 10:04 CET, checked at `5ca14221` (v3.49.1 plus five commits): the
read path is built and has shipped as experimental since v3.35.0; no order can
leave through OpenD, and none of the trading design below is built.

What each capability does on OpenD is in the generated page
[broker-coverage.md](broker-coverage.md), from `internal/daemon/coverage.go`.
The user page is [moomoo-opend.md](../../docs/docs/start/moomoo-opend.md). This
file replaces the build brief, the build handoff and the design review record
of 2026-11-04, which Git keeps at `5ca14221` under `internal-docs/design/` and
`internal-docs/reviews/`.

## The contract

### One broker per daemon

- `[broker] kind` selects `ibkr` (the default) or `opend` at start. A daemon
  builds one broker and one order path and never holds both.
- Two brokers side by side are two daemons. Each needs its own config file,
  socket, `HOME` and XDG config, state, cache and runtime roots. The socket
  alone isolates nothing, because most durable paths follow the XDG roots.
- Every client of a second daemon carries that daemon's environment. A CLI call
  that finds no socket starts a daemon with no flags, so a client with only the
  socket set would start the operator's IBKR configuration on that socket.
- The four policy files resolve under the XDG config root, so two daemons keep
  separate policies.
- The product's `ibkr` namespace for the socket, lock and state directory stays
  under both kinds. It names the product's history, not the broker.
- Under `opend` the daemon never opens the IBKR API socket and never dials an
  IBKR host. The gate is the broker kind, not a nil connector, because a
  reconnect probes the four standard IBKR ports before any connector is built.
  `TestOpenDDaemonNeverDialsIBKR` holds it.

### Ownership

The daemon owns the broker session, the observed state and every write gate.
The CLI, MCP and the app adapt typed contracts. A second broker changes which
process the daemon talks to, not who decides.

- Broker writes stay behind the agent-origin gated CLI with an explicit
  instruction for that transaction in the current turn. Nothing here adds a
  write path, an MCP write tool or an app route.
- The preview token stays a daemon-signed bearer token for a later place flow.
  It is never submit eligibility.
- `[trading].mode` stays the owner's declaration of `disabled`, `paper` or
  `live`. The broker reports which environment an account is, and the daemon
  checks that the two agree before a write.
- Broker free text (`retMsg`) is data. It is quoted on the surface and never
  changes a decision or a state.
- `HealthResult.Broker` is a stable field. Desk binds it as the order route.

### The read seam

`internal/broker` holds the broker-neutral types and the interfaces the daemon
reads through. It is a type package with no I/O, no policy and no state, and it
imports neither `pkg/ibkr`, `pkg/futu` nor `internal/rpc`. The two adapters are
`internal/broker/ibkr` and `internal/broker/opend`.

- The seam covers reads only. The IBKR order path keeps calling the concrete
  connector through `brokerWriteTransactionBinding`. An OpenD order path gets
  its own narrow write interface and binding when it is built.
- Nil means unavailable, never zero. Every result carries its `as_of`, data
  type and source health to the surface.
- A session binding is the value `{Kind, Generation, Epoch}`. The generation is
  the daemon's count of connectors, because a session epoch alone repeats
  across a rebuilt connector. A zero binding is never current.
- The IBKR path changes no behaviour: `pkg/ibkr` and the IBKR goldens stay
  byte-identical, except for the broker leg of the `Capabilities` row.
- A read route that still reaches the IBKR connector outside the seam is listed
  in `internal/daemon/testdata/direct-ibkr-reads.txt`. The list only shrinks,
  and a route on it is not served on OpenD unless
  `TestDirectIBKRReadsAreNotServedOnOpenD` names it as a dual path.
- No new process-wide broker switch (`s.opend != nil`) is added. A handler
  takes its broker from the seam, and the existing switches leave as their
  handlers move.

### State scope

Every scoped state document is keyed by `brokerStateScope{Kind, Account,
Mode}`.

- The zero kind means `ibkr`, and the kind is never written for IBKR. Every
  IBKR key, fingerprint and signed term keeps the bytes it had before the
  second broker, so there is no migration.
- A non-IBKR kind goes inside the account field of a key or hash input, never
  in front of a family prefix, because two readers parse keys by prefix. Record
  bodies and typed terms carry an `omitempty` `broker` field instead.
- Helpers are written for any non-`ibkr` kind, never for `opend` by name, so a
  third kind adds no pass over the scoped files.
- `TestIBKRScopeBytesAreUnchanged` pins the IBKR bytes of every scoped family
  and fails if one account id under two kinds produces the same bytes. If it
  goes red, an IBKR key changed.

### `pkg/futu`, the wire client

`pkg/futu` is a clean-room Go client for OpenD's TCP protocol in the shape of
`pkg/ibkr`. No protobuf type leaves the package.

- Encryption is not implemented, and an OpenD configured with an RSA key
  refuses the connection. The loopback socket is the trust boundary, as it is
  for IB Gateway.
- The SHA-1 of every inbound frame is checked. A mismatch drops the session.
- The session is kept alive by received frames, never by a successful send, so
  an OpenD that answers nothing loses the session.
- A session below `MinServerVersion` (`pkg/futu/session.go`) is refused.
- The client refuses locally before OpenD would, from the one pacing table in
  `pkg/futu/limits.go`, where each number carries its source page and read
  date. The table bounds Canary's own spend only: the subscription and history
  quotas are OpenD-wide, and the daemon learns their state from OpenD's
  answers.
- `test-pkg` holds statement coverage of `./pkg/futu` alone at or above the 80
  percent floor in the `Makefile`.

### The account and mode pin

- The connector is built with its account before it connects and stamps every
  trade header from it. No method takes an account or environment argument, so
  no caller can address another account through this client.
- `[opend] account` is optional. Without it the login's one real account is
  used and binds for the connector's life. No real account, or several, is
  refused, and `canary status` lists them so the owner pins one. A simulated
  account is never picked; it is used only when named.
- The environment (`trdEnv`) is never configured. The connector reads it from
  the account list. Until that reply, or when the list does not report the
  account, every trade-class request fails typed. The connector is never
  re-scoped: a list that drops the account or changes its `trdEnv` drops the
  session.
- `paper` requires an account whose `trdEnv` is simulate, and `live` requires
  real. The blockers keep their IBKR codes (`paper_endpoint_unconfirmed`,
  `live_endpoint_unconfirmed`, `gateway_account_mismatch`) with OpenD wording.
- A real account whose firm has no known base currency refuses its funds
  rather than guessing one from its markets (`ErrUnknownFirm`).

### Prohibitions

- Canary never holds the trading password and never sends OpenD's unlock
  request (protocol 2005). The owner unlocks in OpenD by hand. The unlock
  definition is never vendored, `futu-proto-check` refuses it, and
  `TestNoEncoderCanWriteTheTradeUnlock` holds the client.
- Under `opend` write authorisation refuses every origin with
  `broker_writes_not_served`, because the daemon once reported `can_write` true
  on a simulate account with no broker check. Only the trading build-out
  removes it.
- `[opend] port` and `opend-sim -listen` refuse IBKR's API ports, so a
  misconfiguration cannot point OpenD code at TWS.
- `make restart-daemon` is never run for OpenD work, because it installs the
  worktree build and restarts the operator's own IBKR daemon. The witness stack
  under "Operating steps" has no `make` target that could be mistaken for it.
- An IBKR-only source reads `not_applicable` with the reason "IBKR only" under
  `opend`, never `stale`, and a figure that depends on it is absent with its
  reason, not zero. A reader must not take "off for this broker" for "broken".
- An instrument identity of another broker, or one that disagrees with the
  contract's own `con_id` or symbol, is refused. A method that takes no
  identity refuses one rather than ignoring it, because a dropped identity
  would leave the symbol to decide what is traded.
- The simulator's frame fixtures are not conformance evidence, because the
  client and the simulator are built from the same definitions. A capture from
  a real OpenD goes into `pkg/futu/testdata/frames/` as `opend_<case>.hex`, and
  a disagreement is fixed on the simulator side. No such capture exists yet.
- The simulator reads nothing from the machine it runs on: no config, no XDG
  roots, and no clock unless told `-clock now`.

Six guardrails hold at every landing and release of this path:

- OpenD is never bundled or redistributed. Each user installs it and logs in.
- No real market data enters the repository, the site, fixtures, goldens or
  public output.
- No moomoo or Futu logos. The names say only what the connector talks to, and
  the not-endorsed line stays.
- Canary is not sold on this path. The licence the terms cite is
  non-commercial; a change goes to the owner first.
- The user enters the transaction password in OpenD by hand.
- Vendored definitions stay Apache-2.0 with `LICENSE` and `NOTICE` beside them.
  `NOTICE` records the source (the `moomoo-api` package on PyPI) and its hash.

### Instrument identity

`rpc.InstrumentID` (`internal/rpc/instrument.go`) is the additive, optional
broker-neutral identity. `con_id` stays the IBKR identity: OpenD rows carry
`instrument` and no `con_id`, IBKR rows carry both.

- One stock is netted across brokers by the row's own `Symbol` with
  `InstrumentID.Venue`, through `JoinKey`, and never by `ID`, whose form is per
  broker. The venue is the listing venue, so an IBKR row with only a smart
  route carries no identity and keeps `con_id`.
- `quote.snapshot`, `market.history` and `add.plan` accept an identity. The
  dispatcher rewrites the request to plain contract fields, so no handler and
  no echo carries it.

### The vendored protocol definitions

The definitions are vendored byte-identical under `pkg/futu/internal/pb/proto/`
and the generated Go is committed. Two checks exist, and neither does the
other's job:

- `make futu-proto-check`, a leg of `check`, needs no `protoc`. It binds every
  vendored and generated file to `pkg/futu/internal/pb/MANIFEST`. It cannot
  tell whether the generated code came from these definitions.
- Only a regeneration proves that. A developer runs it before a commit that
  touches the directory and names the run in the commit body. The CI job
  `futu-proto` runs it with a `protoc` it refuses unless the release archive
  matches the manifest's checksum. The job is pinned in the release CI
  contract, so release authority waits for it.

## Trading on OpenD: designed, not built

This section is the only copy of the design. No order can be written: there is
no `trading.opend.*` setting, no write method in `pkg/futu`, and neither
`Trd_PlaceOrder` nor `Trd_ModifyOrder` is vendored. Three pieces it names
exist already: the `ErrTradingDisabled` sentinel, the two protocol ids
(`pkg/futu/limits.go`), and the capacity read `Connector.MaxQuantities`, which
no daemon path calls. It waits for the owner's decision and a paper account, and it is
proven on the simulator first.

- **Switch and paper proof.** The pattern is the TWS order-control one
  ([platform-settings.md](platform-settings.md)). `trading.opend.enabled` is
  the owner's switch: class `safety`, human terminal only, off by default, and
  a change advances the trading-control generation.
  `trading.opend.paper_proven_at` is the daemon's: written once when a paper
  order request on OpenD ends confirmed or pending, read-only, in no
  writability class. A real account accepts a write only with both. Paper works
  once the switch is on. Futu's paper environment needs no unlock, so the proof
  runs with no trading password near Canary.
- **Write binding.** On the pattern of `brokerWriteTransactionBinding`: it
  captures the OpenD connector generation, the session's `connID` and the scope
  at authorisation and revalidates all three immediately before broker I/O. A
  changed account list, a reconnect or a scope mismatch refuses with the
  existing drift error.
- **The lock gates nothing.** OpenD documents no read of the lock state and
  pushes no unlock event, so a remembered lock could never clear. Every live
  write that passes Canary's own gates is sent. OpenD refuses a locked account,
  and that refusal is the order's typed outcome (`broker_locked`, `retMsg`
  quoted, the action "unlock trading in OpenD, then preview and place again").
  Canary keeps only a surface observation from the broker's own answers, shown
  in a `Trading unlock` status row. The refusal's `errCode` is unknown until
  the first real contact, as is whether `Trd_GetMaxTrdQtys` on a real account
  needs the unlock; until then a refusal reads "OpenD refused: <retMsg>".
- **Preview.** OpenD has no what-if. The broker leg is `Trd_GetMaxTrdQtys`:
  `accepted` when the drafted quantity is within the broker's maximum for the
  side, `rejected` when it exceeds it, `unavailable` when OpenD refuses the
  query (cash accounts are not supported, and that is never a pass). The
  message says the leg is a capacity check. `RequiredForSubmit` stays true: no
  preview, no token. Canary's own limits apply before and after as today.
- **Wire.** `Trd_PlaceOrder` and `Trd_ModifyOrder` sit behind the `trading`
  build tag and return `ErrTradingDisabled` in the default build before a frame
  is written. The trading-tagged test run of `pkg/futu` gets its own line in
  `test-pkg`, outside `TRADING_PKG_TESTS`, so `trading-package-scope-check`
  stays exact. Every order-writing request carries `Common.PacketID`, OpenD's
  replay guard.
- **Before the first OpenD write:**
  - The order-path readers that derive a mode from a stored account by the IBKR
    rule (`fill_quotes.go`) or build a scope without a kind
    (`proposal_prepared.go`) go through the scope constructor, and
    `orderJournalRouteIdentity` gains the kind. Today no order or fill exists
    under OpenD, and the second fails closed.
  - `broker` joins the signed-term allowlists of Desk and the companion for
    `rpc.QueuedAuthTerms`. Canary's own list has it
    (`TestQueuedTermsFieldsAreTheSignedContract`).
  - An implied FX rate stops being authority for sizing an order at each of its
    readers: position base values, the rulebook, the mandate and reduction
    measures, `add.plan`, `portfolio.plan` and the protection proposals.

## Owner decisions

Decided:

| Date | Decision |
| --- | --- |
| 2026-11-03 09:49 CET | Futu OpenD becomes the second broker. |
| 2026-11-04 15:53 CET | No fifth design review; the build session cold-reads the fourth review's responses instead. Done. |
| 2026-11-04 16:01 CET | One daemon per broker, with aggregation and routing in Desk. The route is a term of every Desk order. A cross-book measure is a later policy decision, after a real Futu book exists. The policy files on the XDG config root follow from this. |
| 2026-11-04 16:03 CET | Two daemons run side by side with separate state, and one account id under two kinds never produces the same key bytes. Built (`TestLifecycle_TwoBrokersSideBySide`, `TestIBKRScopeBytesAreUnchanged`). |
| 2026-11-04 20:00 CET | `google.golang.org/protobuf` is accepted as a direct product dependency ("Yes, add protobuf"), with the CI job's checksum-pinned `protoc` download. |
| 2026-11-05 07:47 CET | The additive instrument identity in `internal/rpc` is accepted ("Yes, add InstrumentID"). |
| 2026-11-07 08:57 CET | Experimental moomoo ships in v3.35.0. |
| 2026-11-08 | Each row of what OpenD supplies is settled before a capability is built on it (`internal/daemon/coverage.go`). |
| 2026-11-08 19:50 CET | The regime runs on OpenD ("Yes, on OpenD"). An input OpenD does not supply is named in the publication in the reader's words. The warning's words and the market overview's were approved on 2026-11-12 05:09 CET. |
| 2026-11-09 | The build-out plan: move the capabilities OpenD can supply behind the seam one per checkpoint, cheapest first, order sending last; a capability that needs data OpenD lacks stays refused and names the gap. Relayed from Desk's `docs/canary-opend-buildout-handoff-20261111.md`. |
| 2026-11-11 19:19 CET | "Yes, one per process": one Canary process serves one broker, each with its own store, rules and mandate; none merges books. A view across accounts is built in Desk, and the Canary CLI never shows a sum. Relayed from the same Desk note. |

Awaiting the owner:

- **Trading on OpenD**, and which Futu account and OpenD build the owner runs.
- **Whether the OpenAPI agreement permits Canary.** Read on 2026-11-07: the
  published Moomoo API Terms of Use on a regional moomoo site, moomoo's general
  terms, the Skill disclaimer and the vendored `LICENSE` and `NOTICE`. Not
  read: the API disclaimer behind the login, and the "Moomoo API Code
  Non-Commercial Development License Agreement" those terms cite, which was not
  found.
- **The FX rate's source on OpenD** (proposed 2026-11-04 22:20 CET). OpenD
  supplies no quoted rate. A rate implied from the account's own totals is
  built in the meantime; without a sound one a holding reads as not measured.
- **Edge and reconciliation absent on OpenD, the gap named on the surface**
  (proposed: accept; no ack recorded). The path shipped with the proposed
  wording. Trade reconciliation under OpenD has no design, because it rests on
  IBKR Flex statements and nothing replaces them.
- **Whether an OpenD regime may rank on fewer rows**, or take VIX and USD/JPY
  from a public source. VIX, USD/JPY and gamma are always missing on OpenD, so
  by the regime's own rule (`RegimeCurrencyBlankFloor`) it publishes its
  figures and named gaps under "Market state undefined — data incomplete" and
  gives no market verdict.
- **Labels.** What "22/22 sources ok" means above a line of unavailable items
  in the app's Monitor; the "Not on OpenD" wording; what breadth says on OpenD;
  the app's stress card under OpenD.
- **The handbook edit.** The architecture handbook's "Broker seam" section
  still says there is no broker interface, and "Running more than one instance"
  names neither the home directory nor a second client's environment. A draft
  exists outside the repository. It is public writing: it needs a cold read and
  the owner's explicit go.
- **From the multi-broker review of 2026-11-04:** whether the second daemon
  runs permanently under its own LaunchAgent on this Mac (none exists; the
  setup has run only in the witness and the dual-daemon test); whether the Futu
  book is a sleeve under one risk budget or a second mandate with its own (the
  decision of 2026-11-11 gives each process its own mandate); whether one
  freeze and mode switch cover both books; whether one device key is enrolled
  in both constitutions.
- **From the build-out, per the Desk note:** whether to merge the portfolio
  allocation checkpoint; whether OpenD rows join the one-day and one-year
  history follow, left out to protect the seven-day history quota; whether a
  Futu plate-to-sector map is worth a checkpoint; whether the status method
  stays a named dual path.

## What is built

All of it is on main and in v3.49.1; `git log -- internal/broker pkg/futu
internal/cmd/opend-sim` is the history.

- The read seam and both adapters. The regime's reads, the market overview and
  the session helpers have moved behind it since.
- `pkg/futu`, the simulator `pkg/futu/futusim`, `internal/cmd/opend-sim`, the vendored
  definitions and both proto targets.
- The daemon on OpenD: account, positions, quotes, status rows, data health,
  the brief, the instrument identity and the write refusal.
- Quota budgeting: streaming lines for the held names and the regime's names,
  recomputed from the book, and snapshots for the rest. A snapshot-priced
  reading says so. There is no setting and no policy number.
- Holdings that are not stocks are listed apart at OpenD's own value, and the
  book then reads as incomplete (owner's request of 2026-11-05 15:05 CET). A
  lost OpenD session names OpenD (owner's request of 2026-11-05 08:37 CET).
- The regime and portfolio stress on OpenD, since v3.36.0.
- The dual-daemon test, which also proves that a down OpenD socket autospawns
  an OpenD daemon and never an IBKR one.
- The coverage table, its generated page and the call-graph guard.

`cmd/canary-sim` and `make test-sim` are the TWS simulator and hold no OpenD
code.

## What is not built

- Trading on OpenD (the section above).
- Portfolio allocation on OpenD: one commit (`9f63cbe1`) on the branch
  `cc-wt-/opend-allocation-43cc5f`, not on main.
- The remaining moves behind the seam, in the agreed order: technical analysis,
  the market tape, the quotes and positions handlers themselves, then order
  sending last.
- Edge, statement reporting and trade reconciliation under OpenD.

Known limits of what is built:

- `market: hk` works on `quote.snapshot` only. `market.history` and the other
  paths on the shared IBKR normaliser take the venue or the identity.
- A holding that is not analysed appears in the app's portfolio detail, not on
  its Positions tab, and the rulebook's checks do not name it.
- A streaming line carries no bid or ask; only a snapshot does.
- On the simulator's book the rulebook named data gaps on 2026-11-04, before
  the regime ran on OpenD: no excess liquidity for margin headroom, an
  unobserved earnings date, and the risk-capital numbers that belong in the
  owner's policy file.
- SPY is `AMEX` in OpenD's `exchType`. IBKR is expected to say `ARCA`, which
  was not read, and the two would not join. This matters to Desk's cross-book
  work.
- `listTime` reads 1970-01-01 for several instruments; it has no reader.

## Proof pending

One read-only check ran against a real OpenD on 2026-11-07 07:10 CET (OpenD
10.12 build 7208, `serverVer` 1012, one real moomoo US login, isolated roots).
It covered the login, the account list, quote rights, Hong Kong and US quotes,
the refusals for Singapore, Malaysia and Japan, and the seven-day history
window. The same run confirmed: `clientVer` 334 is accepted; a US and a Hong
Kong ETF are `Trust`; an option is `Drvt` and a future `Future`, each with its
multiplier as lot size; an expired option answers `Unknown` and `delisted`
without an error; snapshots work without `QotHeader`; update times are UTC.
Everything else has run only against the simulator.

- Holdings, funds figures and order and fill history on a real account.
- The implied rate against a public rate.
- Funds currency on an account with several markets; whether a position's
  value carries the contract multiplier; what the `currency` field of
  `Trd_GetPositionList` does.
- Whether a login can hold a Singapore quote right. Futu's quote-rights table
  says unsupported and its changelog for OpenD 10.7.6708 says available, so the
  public text claims Hong Kong and US only.
- That the quote right follows the login. This is inferred and untested.
- `MinServerVersion`: declared from the documentation. A session at `serverVer`
  1012 was accepted; the floor itself is unconfirmed.
- That OpenD refuses rather than ignores a request for no encryption when it
  has an RSA key, and the shape of that refusal.
- The quote-right levels per market as OpenD reports them, and the history
  quota's repeat rule on a real answer.
- The per-name earnings warning no longer firing under OpenD: simulator only.
- The app under OpenD since the regime landed. The last recorded inspection
  predates it and showed the stress card as "Fault · transport unavailable".
- The IBKR path through the seam on a live Gateway (`make smoke`, the redacted
  before and after `--json` artifacts), including an IBKR instrument identity
  resolved through it. The replaced files record no such run; the seam has been
  in every release since v3.35.0.
- The first green run of the `futu-proto` CI job. Its commit is on origin/main;
  the job's result was not read for this file.

## Review findings still open

The design had four cold reviews on 2026-11-04, a fifth read by the build
session and a multi-broker review. Every finding not listed here is closed in
code or in the contract above. Each line points to where this file holds it.

- Review 1, finding 2 (the seam's live IBKR proof): "Proof pending".
- Review 1, finding 4 (the lock refusal's `errCode`): the trading section.
- Review 1, finding 18 (fixtures are not conformance evidence): "Prohibitions".
- Review 2, finding 14 (`MinServerVersion` at first contact): "Proof pending".
- Review 2, finding 15; review 4, finding 1; multi-broker review, item 7 (the
  handbook): "Awaiting the owner".
- Multi-broker review, its four open questions: "Awaiting the owner".
- Build correction 4 (order-path readers keep the IBKR rule) and 5 (the signed
  term's allowlists): the trading section.
- Witness findings 2 and 3 (the stress card, the source count): "Labels".
- Witness finding 4 (the rulebook's data gaps): "Known limits".

## Operating steps

The simulator prints its loopback address on one line. The witness refuses to
start unless every path is inside its scratch directory, and it fails if the
operator's socket, stop marker or policy directory changed during the run.

```sh
make opend-sim                      # go run ./internal/cmd/opend-sim -clock now
go run ./internal/cmd/opend-sim -listen 127.0.0.1:0 -book <file> -clock fixed|now \
    -tier <n> -record <fixture> -lock-real
make build && scripts/opend-witness.sh <outdir>
```

A second daemon against the simulator by hand uses one environment for the
daemon and every CLI call, and the worktree's binary by path, never `canary`
from `PATH`.

```sh
export HOME=<dir>/home XDG_CONFIG_HOME=<dir>/config XDG_STATE_HOME=<dir>/state \
       XDG_CACHE_HOME=<dir>/cache XDG_RUNTIME_DIR=<dir>/run \
       CANARY_CONFIG=<dir>/config.toml CANARY_SOCKET=<dir>/canary.sock
# config.toml: [broker] kind = "opend"; [opend] host, port, account
bin/canary daemon --foreground --config "$CANARY_CONFIG" \
    --socket "$CANARY_SOCKET" --log stderr
bin/canary status
```

Bind the protocol definitions to their manifest, and prove their provenance
after a change under `pkg/futu/internal/pb`:

```sh
make futu-proto-check
make futu-proto-regen && git diff --exit-code pkg/futu/internal/pb
```

`make broker-reach-check` fails when a route newly reaches IBKR outside the
seam, and also when a listed one no longer does. In the second case shrink the
list, then regenerate the coverage page if the table changed:

```sh
go -C tools run ./brokerreach -write
make docs-regen
```

An OpenD change is proven by `make test` and then `scripts/opend-witness.sh`
against the simulator. `make smoke` proves nothing about OpenD code, and
`make restart-daemon` is never run for OpenD work: it installs the worktree
build and restarts the operator's own IBKR daemon.

A source that exists only over IBKR needs its id prefix in
`dataHealthIBKROnly` (`internal/daemon/broker_opend_surfaces.go`).

If a regression-spine patch stops applying after a change, re-basing it is a
safety-test change: run the spine on the previous revision first, re-base the
patch in the same commit, and say so in the commit body.

`scripts/opend-real-login-check.py` runs the pending checks on a real moomoo
Singapore or Hong Kong login and prints no account figures. After a landing
that touches the seam, run `make regression-spine-check` by hand on local main,
because it mutates committed HEAD.
