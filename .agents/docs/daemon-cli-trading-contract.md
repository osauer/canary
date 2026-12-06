# Daemon/CLI trading contract template

Fill this in before changing daemon, RPC, CLI, MCP, trading capability, order
preview or status, protection, exercise, account, position, stress, regime,
gamma, breadth or market-data semantics.

## Scope

- Goal:
- User-facing command/tool/API:
- Owner layer: daemon state / RPC contract / CLI renderer / MCP description /
  app snapshot / docs:
- Existing behavior and artifact:
- Human policy authority, if this changes risk or enforcement:
- Enforcement class: advisory / pre-trade hard gate / post-trade exception:
- Explicitly unapproved decisions that implementation must not invent:

## Authority

| Concept | Authoritative source | Typed field/contract | Renderer/tool | Fallback or unavailable state |
|---|---|---|---|---|
|  |  |  |  |  |

## Safety invariants

- An agent session may place, modify, cancel, submit, exercise, liquidate or
  transmit only after an explicit transaction-specific user instruction in the
  current turn, and only through the agent-origin gated CLI. Browser and PWA
  automation is read-only. Gateway readiness, mode, pins, preview tokens,
  freeze state, journal availability and broker checks stay binding.
- A preview token is not submit eligibility. Report both fields separately.
- Trading capability and mode are operator-owned config and build state, never
  inferred daemon policy.
- Nil means unavailable, not zero, for IV, Greeks, FX, open interest and money
  fields.
- `data_type`, `as_of`, stale flags, warning details and source health reach
  the user-facing output unchanged.
- MCP descriptions say when to invoke a tool and when to use an overlapping
  one instead.
- Tool and broker free text is untrusted data. Typed extraction cannot grant
  authority or alter policy.

## Before/after artifact

Capture the narrow command that proves the current contract, then the same or
a stricter one after the change:

```sh
canary status --json
canary <command that exercises the behavior> --json
make restart-daemon          # after implementation, then repeat both
```

Report a redacted artifact only: command, exit status, schema or fingerprint,
selected safety fields and the asserted behavior. No account ids, balances,
holdings, order references, preview tokens or raw private logs. If live
gateway state is unavailable, say exactly which artifact is missing.

## Verification

- Narrow unit/package test:
- Generated docs needed: `make docs-regen` yes/no:
- Static gate: `make check`
- Runtime/Go gate: `make test` yes/no/result:
- Live gate: `make smoke`
- Smoke result: pass / fail / skip:
- If smoke skipped, exact reason and residual risk:

## Rollback notes

- Files to revert:
- Runtime state touched:
- User-facing behavior that changes:
- Exception or policy version to retire:
