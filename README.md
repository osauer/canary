# Canary — Interactive Brokers (IBKR) MCP Server

[![ci](https://github.com/osauer/canary/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/osauer/canary/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/osauer/canary?display_name=tag&sort=semver)](https://github.com/osauer/canary/releases/latest)
[![npm @osauer/canary-mcp](https://img.shields.io/npm/v/@osauer/canary-mcp?label=%40osauer%2Fcanary-mcp)](https://www.npmjs.com/package/@osauer/canary-mcp)
[![license](https://img.shields.io/github/license/osauer/canary)](LICENSE)
[![Canary MCP server](https://glama.ai/mcp/servers/osauer/canary/badges/score.svg)](https://glama.ai/mcp/servers/osauer/canary)
[![Listed on mcpservers.org](https://mcpservers.org/badge.svg)](https://mcpservers.org/servers/canary-mcp)

Local Interactive Brokers (IBKR) Model Context Protocol (MCP) server, risk-desk
CLI, paired phone app and pure-Go Trader Workstation (TWS) wire client
(`pkg/ibkr`). Canary runs beside IB Gateway or TWS: one daemon reads the broker
socket once and attaches source and age to every figure (`null` when
unavailable, never `0`). It groups multi-leg option strategies by underlying,
checks positions every minute against your risk limits, and reconciles IBKR
Activity Flex statements for FX attribution, cash rates, lending fees and
Canary Edge post-trade markouts. No MCP tool transmits, modifies or cancels an
order ([Safety](#safety)).

[Handbook](https://osauer.dev/canary/docs/) · [Install](docs/start/install.md) · [MCP hosts](docs/start/hosts.md) · [MCP tools](docs/reference/mcp-tools.md) · [Canary vs IBKR MCP](docs/start/comparison.md) · [First session](docs/start/first-session.md) · [Broker reporting](docs/start/reporting.md) · [CLI reference](docs/reference/cli.md) · [Go TWS API library](docs/internals/go-client.md) · [`llms.txt`](https://osauer.dev/canary/llms.txt) · [Troubleshooting](docs/start/troubleshooting.md)

## Install

Requires IB Gateway 10.37+ or TWS with
[API socket access enabled](docs/start/install.md#before-you-start), an IBKR Pro
account (paper or live; IBKR Lite has no TWS API), and macOS, Linux, or Windows
via WSL.

### Claude Desktop

On macOS, install the [command line](#command-line), run
`canary setup claude-desktop`, then quit Claude Desktop (Command-Q) and reopen
it so Claude runs your installed binary and tracks updates. Without a terminal,
or on Ubuntu/Debian Linux (Claude Desktop beta), open the Claude Desktop
extension bundle [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb)
in Claude Desktop and restart it. The bundle embeds a static binary without
auto-update, is not code-signed ([verify its checksum](docs/reference/releases.md#verifying-a-download)
against the release's signed `SHA256SUMS`), and does not run on Windows.

### Cursor, Zed and other stdio MCP hosts

With Node 20+, [`@osauer/canary-mcp`](https://www.npmjs.com/package/@osauer/canary-mcp)
downloads the standard binary, verifies its Ed25519-signed checksum and caches
it on macOS, Linux and WSL:

```json
{
  "mcpServers": {
    "canary": {
      "command": "npx",
      "args": ["-y", "@osauer/canary-mcp"]
    }
  }
}
```

Add `"--profile", "desk"` to `args` for the 14-tool read-only daily subset, or
set `"command"` to `/ABSOLUTE/PATH/TO/canary` with `"args": ["mcp"]` without
Node ([MCP hosts](docs/start/hosts.md)).

### Command line

```sh
brew install osauer/tap/canary
# or without Homebrew (needs gpg to verify PGP-signed checksums):
curl -fsSLO https://raw.githubusercontent.com/osauer/canary/main/install.sh
less install.sh
sh install.sh

canary status    # verify Gateway session, account and API settings
canary brief     # daily portfolio, regime and risk summary
```

For Claude Code and Claude Cowork (not Claude Desktop chat), run
`claude plugin marketplace add osauer/canary` then
`claude plugin install canary@canary`. For IBKR Activity Flex statement
reconciliation, FX attribution, cash rates and Canary Edge, run
`canary setup reporting` (or ask Claude to open Canary broker reporting) to
verify and store your Query ID and token on a local `127.0.0.1` page
([guide](docs/start/reporting.md)). For the paired phone app, run `canary app`,
then `canary app pair`, and scan the QR code.

<details>
<summary>Upgrading from v4 to v5</summary>

Commands and policy files stay in place. The first v5.1+ start upgrades stored
state one-way. Breaking contract updates cover `--json` stderr errors, `null`
for omitted IBKR account amounts, rejected unknown MCP arguments and the `/v5`
Go module path ([Moving from v4 to v5](https://osauer.dev/canary/docs/reference/releases.html#moving-from-v4-to-v5)).
</details>

![Canary daily brief terminal output showing portfolio risk status, policy adherence, mandate budget, market regime, breadth, and dealer gamma](site/screens/cli-brief.webp)

## Canary vs IBKR's official MCP connector

Both connectors can run side by side ([full comparison, including community wrappers](docs/start/comparison.md)).

| | IBKR's official connector | Canary |
|---|---|---|
| Runtime | Hosted remote MCP on IBKR's servers | Local daemon beside IB Gateway or TWS (stdio MCP) |
| Order authority in MCP | Drafts orders for IBKR submission; separate Autonomous Trading mode trades ring-fenced cash on eligible accounts | Untransmitted TWS limit day drafts only ([Safety](#safety)); no transmit, modify or cancel tools |
| Risk checks | Not listed | 20-rule engine and historical-simulation risk budget checked every minute |
| Evidence & statements | Live balances, positions, quotes, orders | Source and age on every figure (`null` != `0`), grouped option strategies, Flex reconciliation, FX, lending fees, Edge, regime and breadth |
| Surfaces | Browser, phone and remote MCP clients | Identical local figures across MCP, `--json` CLI, paired phone app and Go client |

## Safety

Canary ships two binaries. Standard downloads (`install.sh`, Homebrew,
`@osauer/canary-mcp`, standard tarballs and `canary.mcpb`) compile out every
path that transmits an order to the market. They can stage an untransmitted
limit day draft in TWS for a stock, an ETF, a single option contract or a debit
roll of a held long option into a later expiry; the line waits in TWS until you
press Transmit. No installer or updater selects the trading binary.

Order execution requires downloading the separate `canary-trading` archive. It
sends orders you confirm, orders an agent places via the gated CLI, or orders
under a policy bucket, live strategy or queued authorisation confirmed on a
paired device through Canary Desk (a private project). Policy lists ship empty
and nothing ships armed. Outside those authorities, `canary-trading` acts on
its own in only three cases, none of which buys or oversells. It shrinks or
cancels a stop Canary placed when held shares drop or a Canary sale needs them;
tries once on the same day to restore that stop if the sale fails; and cancels
an unconfirmed buy whose attached stop IBKR refused.

Every order binds to one pinned account, client ID and mode, consumes a
draft-specific preview token, records an origin-tagged journal entry before
send, and passes `[order_limits]` (scaling with net liquidation value, NLV),
the whole-book mandate gate and `trading.freeze`. Shell-capable agents trade
only via the gated CLI: Canary enforces your limits but cannot verify chat
intent, so grant shell access only to agents you trust. `[order_limits]` also
bounds how many drafts can wait or be staged per day. Details:
[Gated orders](docs/operate/orders.md) and [SECURITY.md](SECURITY.md).

## Privacy

Canary has no telemetry and sends no account IDs, balances, quantities or P&L
to the maintainer. [PRIVACY.md](PRIVACY.md) lists every outbound request.

## Go TWS API library and other brokers

Module `github.com/osauer/canary/v5` provides the clean-room Go TWS wire client
(`pkg/ibkr`), loopback TWS simulator (`pkg/ibkr/twssim`), local daemon client
(`pkg/canary`) and fake daemon test kit (`pkg/canarytest`); match the module
version to `canary version` ([Go client guide](docs/internals/go-client.md),
[`pkg.go.dev`](https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr)). With
`kind = "opend"` under `[broker]` in `~/.config/ibkr/config.toml`, Canary also
provides experimental read-only stock and ETF support for Futu and moomoo via
local OpenD ([OpenD guide](docs/start/moomoo-opend.md)).

## Project and legal

[Releases and support](docs/reference/releases.md) · [Contributing](.github/CONTRIBUTING.md) · [Changelog](CHANGELOG.md) · [GitHub Issues](https://github.com/osauer/canary/issues)

Independent MIT-licensed open-source software ([LICENSE](LICENSE)) by
[Oliver Sauer](https://osauer.dev/), unaffiliated with Interactive Brokers
Group, Inc. or Futu. `pkg/ibkr` redistributes no IBKR code, jars or market
data; `pkg/futu` includes Apache-2.0 protocol definitions from Futu's public
client ([NOTICE](pkg/futu/internal/pb/proto/NOTICE)). Not investment advice.
