# Owner watchlist

Canary owns one ordered list of at most 20 distinct USD SMART stock underlyings,
a version-1 `watchlist` state document in `daemon.db`. Desk consumes this list
and keeps no authoritative copy. Read this before changing
`internal/daemon/watchlist.go` or `canary watchlist`.

State, checked against the code 2026-12-06 10:07 CET: built.

## Contract

- The list is a preference. It never authorises a trade or changes risk policy.
- Reading or editing it needs no gateway connection, quote or contract lookup.
- Each entry has exactly `symbol`, `con_id`, `sec_type`, `currency`, `exchange`.
  Only `STK`, `USD`, `SMART` are accepted.
- `con_id` 0 means unresolved owner input. A positive id is never silently
  replaced. Adding an existing symbol with a different identity fails; use
  `replace`.
- Revision 0 means never written. The first accepted mutation creates revision
  1, even for an empty list. Missing or corrupt storage returns an error, never
  an apparently pristine list.
- Revision 0 never triggers an implicit seed or import. No code reads the
  retired `~/.local/share/ibkr/watchlist.json`.
- MCP has no watchlist mutation. The Go client exposes only `Client.Watchlist`.

## Mutations and retries

`watchlist.replace`, `.add` and `.remove` require `expected_revision` and an
immutable `request_id`; the document and its receipt are saved in one
transaction.

- Replaying a request id with its original terms returns the current list with
  `replay: true`. An old retry never reapplies an old list.
- Reusing a request id with changed terms fails with `watchlist_conflict`.
- A timeout or lost connection leaves the outcome unknown: retry the same
  request id. A newer revision on reread proves neither conflict nor
  non-application.
- The CLI performs one compare-and-swap and never retries a write silently.
- Desk's migration may copy a legacy Desk list only with expected revision 0.
  Any accepted list, an intentional empty one included, wins over it.

## Commands

```sh
canary watchlist list --json
canary watchlist add SYNTH --con-id 17 --json
canary watchlist remove SYNTH --expected-revision 1 --request-id owner-remove-1 --json
canary watchlist replace --spec - --json
```

`replace` reads one strict JSON object from stdin or a private file. A `list`
snapshot is not a replace request.

```json
{"symbols":[],"expected_revision":1,"request_id":"owner-clear-1"}
```

Every error exits nonzero. With `--json`, only a daemon `watchlist_conflict`
prints a structured error on stdout (`{"error":{"code":"watchlist_conflict",…}}`).
