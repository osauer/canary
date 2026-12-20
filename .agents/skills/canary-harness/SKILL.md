---
name: canary-harness
description: Use the repo-local Canary MCP/CLI for Interactive Brokers account, market, Edge performance review, rulebook, stress, proposal, opportunity, and order investigations while developing the trading harness. Read/preview first; explicit current-turn broker writes use only the gated CLI.
---

# Investigate with Canary

Read before you write. Use the typed `canary` MCP tools for reads; use
`canary ... --json` when MCP is unavailable or the work needs an exact,
reproducible CLI artifact. The [command catalog](../../../claude-plugin/skills/canary/SKILL.md)
says which tool or command answers which question.

- Authority is the root `AGENTS.md`: a broker write or a staging call needs
  the user's instruction for that exact transaction in the current turn, and
  settings, freeze and policy writes are the owner's.
- Report what the evidence says, not more: nil is unavailable, live, delayed
  and stale stay distinct, and local order history is intent, not a broker
  statement. Return "insufficient data" before guessing.
- Before calling a change done, run the `canary-verify` skill.
