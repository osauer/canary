---
name: canary-verify
description: Prove a Canary change works by running it from this tree against the TWS simulator, then try one case that must fail, and show both outputs. Use before calling any daemon, CLI, MCP, RPC, order-path or app change done; tests passing is not enough.
---

# Verify a Canary change

Tests prove the properties they exercise. This proves the change does what
it was meant to, run end to end, before anyone calls it done. Nothing here
touches the live account.

1. **Say what should now be different**: the surface (command, MCP tool,
   RPC, order path, app screen) and the output or behaviour you expect.

2. **Run it from this tree against the simulator.** `canary-sim` starts the
   real daemon built from this checkout against a simulated TWS with a
   synthetic book and a placeholder account. It needs no Gateway and no
   `~/.config/ibkr`, and writes only under its own directory.

   | Change | Run |
   | --- | --- |
   | CLI command, daemon or RPC read path | `go run ./cmd/canary-sim exec <command> [flags]` (boots, runs, cleans up; about 5 s) |
   | Several commands, or state that must change between them | `go run ./cmd/canary-sim -dir /tmp/cv1`, then `go run ./cmd/canary-sim ctl -dir /tmp/cv1 …` ([simulator guide](../../../internal-docs/guides/tws-simulator.md)) |
   | MCP tool | `go run ./cmd/canary-sim mcp` and call the tool over stdio |
   | Order path, or what Canary sends the broker | a scenario in `make test-sim` |
   | Stored state or how the daemon reads it | `make store-compat-check STORE_COMPAT_PREVIOUS=<running build>` |
   | App (SPA) | `make app-render-check` (the production app rendered with synthetic data) |

3. **Try one case that must fail** and check it fails the right way: an
   unknown symbol, a missing flag, a refused write, an empty book. A change
   that only works on the happy path is not verified.

4. **Show the evidence** in the report: each command you ran and the lines of
   output that prove the point, the failing case included. Simulator output
   is synthetic and may be quoted.

5. **Live, only after landing.** Once the commit is on local main and
   installed, run the changed command read-only against the live daemon and
   report it redacted. Never a broker write. `make restart-daemon` installs
   it only where Canary Desk's app does not run the daemon (Environments in
   `AGENTS.md`); where it does, the live check waits for Desk's next install.
   Behaviour that depends on time or the market is `proof pending: <the next
   real occurrence>`, not fixed.
