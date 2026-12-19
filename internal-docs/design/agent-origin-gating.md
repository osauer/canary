# Agent-origin gating for broker writes

Every broker write carries an origin that says who asked. For anyone adding a
write path or an adapter. Built; checked against the code 2026-12-06 10:05
CET. The public statement is [SECURITY.md](../../SECURITY.md).

- Origin is audit metadata. It grants nothing and blocks nothing by itself:
  since 2026-06-20 agent-origin paper and live writes pass the same gate as
  human writes. The typed live acknowledgement was removed 2026-06-11.
- The gate is the daemon's one write check (`authorizeBrokerWriteTransaction`):
  trading build, mode, connected gateway, pinned account and client id, a
  single-use WhatIf-accepted preview token where one applies, a writable
  journal, broker checks and `trading.freeze`. A preview token is not submit
  eligibility.
- Origins (`OrderOrigin*` in `internal/rpc/rpc.go`): `agent`, `human-tty`,
  `human-paired-device`, and the daemon's own `daemon-preauthorised`,
  `daemon-owner-queued`, `daemon-protective-guard` and `desk-automatic`,
  each accepted only while its sender holds a grant for that exact write.
- A missing or unknown origin is `agent`. A new adapter must opt in to a
  human origin.
- The CLI classifies as `agent` on any agent marker in the environment or a
  stdin that is not a terminal (`internal/cli/origin.go`). `CANARY_AGENT_CONTEXT`
  can only restrict; no variable or flag yields `human-tty`.
- `trading.freeze` and the TWS order control switch change only from a human
  terminal, in every mode (`settingsOriginRefusal`). The trading-limit
  settings writes were retired 2026-10-05 20:28 CEST: the limits live in the
  risk constitution's `[order_limits]`, and the floor override is a
  human-only `canary policy override`.
- Cancel passes the freeze, because it only reduces risk; its origin is
  still journaled.
- The MCP surface has no tool that places, changes or cancels an order and
  returns no preview token; agents write through the gated CLI. Its one
  broker write is staging an untransmitted order in TWS, which carries the
  agent origin and its own token scope ([order-staging.md](order-staging.md)). `claude-plugin/hooks/canary-pre-tool-use.sh` is a
  client-side second check on write verbs.
- The journal records the origin of every write, and the order reads serve
  it; a hand order in TWS has none, never a guessed one. The pre-authorised
  scheduler holds a due submission while an order that is not the machine's
  own, placed or modified since its record was created, still works. The
  machine's own origins are `daemon-preauthorised`, `daemon-owner-queued`,
  `daemon-protective-guard`, `desk-automatic` and `agent`; a hand order in TWS
  and a `human-tty` or `human-paired-device` order are not.

Accepted risks: origin is an interlock, not a security boundary. A same-user
process can forge it or call the socket as `human-tty`; the preview token,
the pins and the freeze still apply. A paired app request is stamped
`human-paired-device` whether a person or browser automation clicked, so
project agents keep paired-browser work read-only.
