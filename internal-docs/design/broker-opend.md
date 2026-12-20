# Futu OpenD as a second broker

The contract for reading a Futu or moomoo account through OpenD, Futu's local
gateway, beside IBKR. For anyone who changes `internal/broker`, `pkg/futu`, the
daemon's OpenD paths or the order path that will follow. The read path ships as
experimental; no order can leave through OpenD. Per-capability behaviour is in
the generated [broker-coverage.md](broker-coverage.md); the user page is
[moomoo-opend.md](../../docs/docs/start/moomoo-opend.md).

## One broker per daemon

- `[broker] kind` selects `ibkr` (default) or `opend` at start; a daemon holds
  one broker and one order path. Two brokers are two daemons, each with its
  own config file, socket, `HOME` and XDG roots (most durable paths and the
  four policy files follow the XDG roots, so the socket alone isolates
  nothing). Every client of a second daemon carries its environment: a CLI
  call that finds no socket starts a daemon with no flags, i.e. the operator's
  IBKR configuration. The `ibkr` socket, lock and state namespace stays under
  both kinds.
- Under `opend` the daemon never opens the IBKR API socket nor dials an IBKR
  host; the gate is the broker kind, not a nil connector, because a reconnect
  probes the four IBKR ports before any connector exists.
- The daemon owns the session, observed state and every write gate. Broker
  writes stay behind the agent-origin gated CLI with an explicit instruction
  for that transaction in the current turn; nothing here adds a write path, an
  MCP write tool or an app route. The preview token is never submit
  eligibility. `[trading].mode` is the owner's declaration, checked against the
  broker-reported environment before a write. Broker free text (`retMsg`) is
  quoted, never decides. `HealthResult.Broker` is stable; Desk binds it as the
  order route.

## The read seam and state scope

- `internal/broker` holds broker-neutral types and read interfaces: no I/O,
  policy or state, no import of `pkg/ibkr`, `pkg/futu` or `internal/rpc`.
  Adapters: `internal/broker/ibkr`, `internal/broker/opend`. The seam covers
  reads only; an OpenD order path gets its own narrow write interface beside
  `brokerWriteTransactionBinding`.
- Nil means unavailable, never zero; every result carries `as_of`, data type
  and source health. A session binding is `{Kind, Generation, Epoch}` (the
  generation counts connectors, since an epoch repeats across a rebuild); a
  zero binding is never current.
- The IBKR path changes no behaviour: `pkg/ibkr` and the IBKR goldens stay
  byte-identical except the broker leg of `Capabilities`.
- A route that still reaches the IBKR connector outside the seam is listed in
  `internal/daemon/testdata/direct-ibkr-reads.txt`; the list only shrinks, and a
  listed route is not served on OpenD unless
  `TestDirectIBKRReadsAreNotServedOnOpenD` names it a dual path.
  `make broker-reach-check` fails both ways. No new process-wide broker switch
  (`s.opend != nil`) is added.
- Scoped state is keyed by `brokerStateScope{Kind, Account, Mode}`. The zero
  kind means `ibkr` and is never written, so every IBKR key, fingerprint and
  signed term keeps its bytes. A non-IBKR kind goes inside the account field,
  never before a family prefix (readers parse by prefix); bodies and typed
  terms carry an `omitempty` `broker` field. Helpers serve any non-`ibkr` kind.
  `TestIBKRScopeBytesAreUnchanged` pins the IBKR bytes and fails if one account
  under two kinds gives the same bytes.

## `pkg/futu` and the account pin

- A clean-room client of OpenD's TCP protocol; no protobuf type leaves it. No
  encryption: an OpenD with an RSA key refuses, and loopback is the trust
  boundary. Every inbound frame's SHA-1 is checked (a mismatch drops the
  session); received frames, never sends, keep the session alive. Below
  `MinServerVersion` (`pkg/futu/session.go`) is refused.
- Pacing is refused locally from the one table in `pkg/futu/limits.go` (each
  number with its source and read date); it bounds Canary's own spend, while
  OpenD-wide quotas are learned from OpenD's answers. Quote budgeting has no
  setting and no policy number. `test-pkg` holds `./pkg/futu` coverage at the
  80 percent `Makefile` floor.
- The connector is built with its account and stamps every trade header; no
  method takes an account or environment. `[opend] account` is optional:
  without it the login's one real account binds for the connector's life; none
  or several is refused and listed by `canary status`; a simulated account is
  used only when named.
- `trdEnv` is never configured: it is read from the account list, trade-class
  requests fail typed until then, and a list that drops the account or changes
  its `trdEnv` drops the session. `paper` needs simulate, `live` real; blockers
  keep their IBKR codes (`paper_endpoint_unconfirmed`,
  `live_endpoint_unconfirmed`, `gateway_account_mismatch`). A real account of a
  firm with no known base currency refuses its funds (`ErrUnknownFirm`).

## Prohibitions

- Canary never holds the trading password and never sends the unlock request
  (protocol 2005); the owner unlocks in OpenD by hand. The unlock definition is
  never vendored (`futu-proto-check` refuses it;
  `TestNoEncoderCanWriteTheTradeUnlock`).
- Under `opend` write authorisation refuses every origin with
  `broker_writes_not_served` until the trading build-out removes it.
- `[opend] port` and `opend-sim -listen` refuse IBKR's API ports.
- `make restart-daemon` is never run for OpenD work (it restarts the operator's
  IBKR daemon). `make smoke` proves nothing about OpenD; an OpenD change is
  proven by `make test` and `scripts/opend-witness.sh` against
  `make opend-sim`.
- An IBKR-only source reads `not_applicable` ("IBKR only"), never `stale`, and
  a figure resting on it is absent with its reason, not zero; its id prefix
  goes in `dataHealthIBKROnly` (`internal/daemon/broker_opend_surfaces.go`).
- An identity of another broker, or one disagreeing with the contract's
  `con_id` or symbol, is refused; a method that takes no identity refuses one.
- Simulator fixtures are not conformance evidence. A real capture goes into
  `pkg/futu/testdata/frames/` as `opend_<case>.hex`, and a disagreement is
  fixed on the simulator side. The simulator reads nothing from its machine
  (no config, no XDG roots, no clock unless `-clock now`).
- At every landing and release: OpenD is never bundled or redistributed; no
  real market data in the repository, site, fixtures, goldens or public output;
  no moomoo or Futu logos, and the not-endorsed line stays; Canary is not sold
  on this path (the cited licence is non-commercial; a change goes to the owner
  first); the user enters the transaction password in OpenD; vendored
  definitions stay Apache-2.0 with `LICENSE` and `NOTICE` (source and hash).

## Identity and vendored definitions

- `rpc.InstrumentID` (`internal/rpc/instrument.go`) is the additive
  broker-neutral identity; `con_id` stays IBKR's, and OpenD rows carry only
  `instrument`. A stock nets across brokers by `Symbol` with
  `InstrumentID.Venue` (`JoinKey`), never by `ID`. `quote.snapshot`,
  `market.history` and `add.plan` accept an identity, rewritten to plain
  contract fields by the dispatcher.
- Definitions are vendored byte-identical under `pkg/futu/internal/pb/proto/`
  with generated Go committed. `make futu-proto-check` binds them to
  `pkg/futu/internal/pb/MANIFEST` but cannot prove the generated code came from them; only a
  regeneration does (`make futu-proto-regen`, named in the commit body). CI
  job `futu-proto` regenerates with a checksum-pinned `protoc` and is pinned in
  the release CI contract.

## Trading on OpenD: designed, not built

The only copy of the design. It waits for the owner's decision and a paper
account and is proven on the simulator first. Existing pieces:
`ErrTradingDisabled`, the two protocol ids (`pkg/futu/limits.go`), the uncalled
`Connector.MaxQuantities`.

- **Switch and paper proof.** As TWS order control
  ([platform-settings.md](platform-settings.md)): `trading.opend.enabled`
  (class `safety`, human terminal only, off by default, advances the
  trading-control generation) and the daemon's read-only
  `trading.opend.paper_proven_at`, written once when a paper order request ends
  confirmed or pending. A real account accepts a write only with both.
- **Write binding.** Captures connector generation, `connID` and scope at
  authorisation and revalidates all three right before broker I/O.
- **The lock gates nothing.** OpenD has no lock read or unlock event; OpenD's
  refusal is the typed outcome `broker_locked` (`retMsg` quoted, "unlock
  trading in OpenD, then preview and place again"), until its `errCode` is
  known "OpenD refused: <retMsg>". Canary keeps only a surface observation from
  OpenD's answers, in a `Trading unlock` status row.
- **Preview.** The broker leg is `Trd_GetMaxTrdQtys`: `accepted` within the
  side's maximum, `rejected` above, `unavailable` when refused (never a pass).
  `RequiredForSubmit` stays true.
- **Wire.** `Trd_PlaceOrder` and `Trd_ModifyOrder` behind the `trading` tag,
  `ErrTradingDisabled` before a frame otherwise; their tagged tests get a
  `test-pkg` line outside `TRADING_PKG_TESTS`, so
  `trading-package-scope-check` stays exact. Every order request carries
  `Common.PacketID`.
- **Before the first write:** mode-by-IBKR-rule readers (`fill_quotes.go`) and
  kindless scopes (`proposal_prepared.go`) go through the scope constructor and
  `orderJournalRouteIdentity` gains the kind; `broker` joins Desk's and the
  companion's signed-term allowlists for `rpc.QueuedAuthTerms`; an implied FX
  rate stops being sizing authority at each reader (position base values,
  rulebook, mandate and reduction measures, `add.plan`, `portfolio.plan`,
  protection proposals).

Also not built: portfolio allocation on OpenD, the remaining seam moves
(technical analysis, market tape, quotes and positions handlers, order sending
last), and Edge, statement reporting and reconciliation under OpenD.

## Owner decisions

| Date | Decision |
| --- | --- |
| 2026-11-03 09:49 CET | Futu OpenD becomes the second broker. |
| 2026-11-04 16:01 CET | One daemon per broker, aggregation and routing in Desk; the route is a term of every Desk order; a cross-book measure waits for a real Futu book. |
| 2026-11-04 16:03 CET | Two daemons side by side with separate state; one account under two kinds never gives the same key bytes. |
| 2026-11-04 20:00 CET | `google.golang.org/protobuf` accepted as a direct dependency, with CI's checksum-pinned `protoc`. |
| 2026-11-05 07:47 CET | The additive instrument identity accepted. |
| 2026-11-05 08:37 CET | A lost OpenD session names OpenD. |
| 2026-11-05 15:05 CET | Non-stock holdings are listed apart at OpenD's value, and the book reads incomplete. |
| 2026-11-07 08:57 CET | Experimental moomoo ships in v3.35.0. |
| 2026-11-08 | Each row of what OpenD supplies is settled before a capability is built on it. |
| 2026-11-08 19:50 CET | The regime runs on OpenD; a missing input is named in the reader's words (approved 2026-11-12 05:09 CET). |
| 2026-11-09 | Capabilities move behind the seam one per checkpoint, cheapest first, order sending last; one needing data OpenD lacks stays refused and names the gap. |
| 2026-11-11 19:19 CET | One process serves one broker, with its own store, rules and mandate; none merges books; the cross-account view is Desk's and the Canary CLI never shows a sum. |

Awaiting the owner: trading on OpenD; whether the OpenAPI agreement permits
Canary (the cited non-commercial licence agreement was not found); the FX
rate's source (an implied rate stands in, else a holding reads not measured);
Edge and reconciliation absent with the gap named (proposed, no ack); whether
an OpenD regime may rank on fewer rows or take VIX and USD/JPY publicly (VIX,
USD/JPY and gamma are always missing, so by `RegimeCurrencyBlankFloor` it
publishes under "Market state
undefined — data incomplete"); OpenD labels (source count, "Not on OpenD",
breadth, the stress card); the handbook's "Broker seam" edit (public writing);
a permanent second daemon; the Futu book as a sleeve or its own mandate; one
freeze, mode switch and device key or two; history follow for OpenD rows; a
plate-to-sector map.

Known limits: `market: hk` works on `quote.snapshot` only; an unanalysed holding
shows in portfolio detail, not Positions, and the rulebook does not name it; a
streaming line has no bid or ask; SPY is `AMEX` in OpenD and expected `ARCA` in
IBKR, so they would not join.

Proof pending: everything past one read-only check on a real OpenD (login,
account list, quote rights, HK and US quotes, history window): real holdings,
funds and fills, the implied rate, multi-market funds currency and position
multipliers, Singapore quote rights, `MinServerVersion` as a floor, the RSA
refusal, and the IBKR path through the seam on a live Gateway.
`scripts/opend-real-login-check.py` runs them on a real login without printing
account figures.

## Running a second daemon

One environment for the daemon and every CLI call, and the worktree binary by
path, never `canary` from `PATH`:

```sh
export HOME=<dir>/home XDG_CONFIG_HOME=<dir>/config XDG_STATE_HOME=<dir>/state \
       XDG_CACHE_HOME=<dir>/cache XDG_RUNTIME_DIR=<dir>/run \
       CANARY_CONFIG=<dir>/config.toml CANARY_SOCKET=<dir>/canary.sock
# config.toml: [broker] kind = "opend"; [opend] host, port, account
bin/canary daemon --foreground --config "$CANARY_CONFIG" --socket "$CANARY_SOCKET"
```

A regression-spine patch re-based after a change is a safety-test change: run
the spine on the previous revision first and re-base in the same commit. After a
landing that touches the seam, run `make regression-spine-check` by hand on
local main (it mutates HEAD).
