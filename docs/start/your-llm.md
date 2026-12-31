# Connect your Interactive Brokers account to the LLM you already use

Updated: 2026-12-30 08:56 CET

Canary embeds no language model. It runs a local Model Context Protocol (MCP)
server over stdio beside IB Gateway or Trader Workstation (TWS), so any local
desktop, editor or CLI assistant on that machine can query your Interactive
Brokers (IBKR) account through whichever model the host uses.

## Host setup and regional availability

Install Canary ([Install and first run](install.md)), then connect Claude
Desktop, Claude Code, Claude Cowork, Cursor, Continue, Zed or any local stdio
host using [Connect an MCP host](hosts.md) (browser-tab chats cannot spawn local
stdio servers).

Where Claude is unavailable (Anthropic's
[supported regions](https://www.anthropic.com/supported-countries) as of
November 2026 excluded Hong Kong, Macau and mainland China), the CLI, paired
app and other MCP hosts work identically with alternative hosted or local
models.

## Where your account data goes

Canary requires no account sign-up and sends no telemetry. Whatever an
assistant reads through an MCP tool is sent by your host to its configured
model provider under that provider's terms; a local model keeps tool outputs on
your machine (subject to your host's own telemetry settings). Canary also
queries public publishers such as Nasdaq by held ticker without quantities or
account IDs; [PRIVACY.md](https://github.com/osauer/canary/blob/main/PRIVACY.md)
maps every outbound request.

## Starter questions

- "What needs my attention today?" (calls `canary_brief` and flags stale or missing inputs)
- "Which positions breach my risk rules?" (calls `canary_rules` and notes if limits are still unreviewed defaults)
- "What is my net exposure by underlying?"
- "Is Hong Kong open now, and when does the lunch break end?"
- "How did prices move 1, 5 and 20 sessions after my trades this year?" (requires [broker reporting](reporting.md); descriptive history, never a forecast)

## Order boundary

No MCP tool transmits, modifies or cancels an order in any build; apart from
opening the local `127.0.0.1` statement setup page and staging untransmitted
drafts in TWS ([Staged orders](../operate/orders.md#staged-orders)), every tool
is read-only ([Agentic trading](agentic-trading.md)).
