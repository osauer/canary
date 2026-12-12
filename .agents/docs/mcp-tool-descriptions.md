# MCP tool descriptions are documentation

Adding or changing a tool under `internal/mcp/` (most live in `tools.go`, a few in their own files): every `Description` string and every parameter `description` in the JSON schema is what an LLM reads to decide whether to invoke the tool. Hold them to documentation standard, not implementation comment standard:

- **Tells the model when to invoke** — the use case in the user's language ("what you own", "is the regime favorable"), not just "calls handleX RPC".
- **Tells the model when NOT to invoke** — name the overlapping tool a confused LLM might pick instead (e.g. `canary_proposals` sends option exercise to `canary_opportunities`).
- **Parameter descriptions explain semantics, not just type** — case-sensitivity, defaults, what good values look like.

After changes run `make docs-regen` to update `docs/docs/reference/mcp-tools.md`; `make check` enforces no drift via `docs-check`.
