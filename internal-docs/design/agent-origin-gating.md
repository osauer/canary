# Agent-origin gating for broker writes

Every broker write carries an origin, a label that says who asked for it. The
origin is recorded for audit. By itself it does not decide whether the
write goes through: the daemon's write gate decides that. The public
statement is [SECURITY.md](../../SECURITY.md).

- Origin is audit metadata. It grants nothing and blocks nothing by itself:
  agent-origin paper and live writes pass the same gate as human writes.
- There is no typed live acknowledgement.
- The gate is the daemon's one write check,
  `authorizeBrokerWriteTransaction`. It checks the trading build, the mode,
  the connected gateway, the pinned account and client id, and a writable
  journal. Where a preview token applies, it must be single-use and accepted
  by the broker's WhatIf. The broker checks and `trading.freeze` apply too.
- A preview token is not submit eligibility.

Preview token, WhatIf (IBKR's check of an order without placing it) and
the freeze are defined in the
[glossary](../../docs/docs/understand/glossary.md).

The origins are the `OrderOrigin*` constants in `internal/rpc/rpc.go`:
`agent`, `human-tty` and `human-paired-device`, and the daemon's own
`daemon-preauthorised`, `daemon-owner-queued`, `daemon-protective-guard` and
`desk-automatic`. Each of the daemon's own origins is accepted only while its
sender holds a grant for that exact write.

- A missing or unknown origin is `agent`. A new adapter must opt in to a
  human origin.
- The CLI classifies a command as `agent` when the environment carries any
  agent marker, or when stdin is not a terminal (`internal/cli/origin.go`).
  `CANARY_AGENT_CONTEXT` can only restrict. No variable or flag yields
  `human-tty`.
- `trading.freeze` and the TWS order control switch
  ([tws-order-control.md](tws-order-control.md)) change only from a human
  terminal, in every mode (`settingsOriginRefusal`).
- The trading-limit settings writes are retired. The limits live in the risk
  constitution's `[order_limits]` ([risk-policy.md](risk-policy.md)), and
  the floor override is a human-only `canary policy override`.
- A cancel passes the freeze, because it only reduces risk. Its origin is
  still journaled.
- The MCP surface has no tool that places, changes or cancels an order, and
  it returns no preview token. Agents write through the gated CLI. The one
  broker write MCP makes is staging an untransmitted order in TWS, which
  carries the agent origin and its own token scope
  ([order-staging.md](order-staging.md)).
  `claude-plugin/hooks/canary-pre-tool-use.sh` is a second check on write
  verbs, on the client side.
- The journal records the origin of every write, and the order reads serve
  it. A hand order in TWS has no origin, and Canary never guesses one.
- An order is the machine's own when its origin is `daemon-preauthorised`,
  `daemon-owner-queued`, `daemon-protective-guard`, `desk-automatic` or
  `agent`. A hand order in TWS is not the machine's own, and neither is a
  `human-tty` or `human-paired-device` order. The pre-authorised scheduler
  holds a due submission while an order that is not the machine's own still
  works, if that order was placed or modified since the submission's record
  was created.

Accepted risks: origin is an interlock, not a security boundary. A process
running as the same user can forge it, or call the socket as `human-tty`.
The preview token, the pins and the freeze still apply. A paired app request
is stamped `human-paired-device` whether a person or browser automation
clicked, so project agents keep paired-browser work read-only.
