# Canary

[![ci](https://github.com/osauer/canary/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/osauer/canary/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/osauer/canary?display_name=tag&sort=semver)](https://github.com/osauer/canary/releases/latest)
[![license](https://img.shields.io/github/license/osauer/canary)](LICENSE)
[![Canary MCP server](https://glama.ai/mcp/servers/osauer/canary/badges/score.svg)](https://glama.ai/mcp/servers/osauer/canary)
[![Listed on mcpservers.org](https://mcpservers.org/badge.svg)](https://mcpservers.org/servers/canary-mcp)

繁體中文：[網站及入門指南](https://osauer.dev/canary/zh-hant/) · 简体中文：[网站及入门指南](https://osauer.dev/canary/zh-hans/)

**Local Interactive Brokers (IBKR) MCP server, risk-desk CLI, paired phone app
and Go TWS API library. It reads your account for you and your AI agent, checks
it against your limits, and, in the optional trading build, places the trades
you authorise.**

Canary is for someone who runs their own IBKR account and wants it read the
same way every day. It runs on your machine beside IB Gateway or TWS, as a
daemon, a command line and an MCP server. It says what needs attention today,
checks your positions against limits you set and names the ones they breach,
and shows exposure by underlying. Canary Edge shows what the price did after
your past trades, from your broker statements. The same readings come as text,
as JSON, in a paired phone app, and as MCP tools for hosts such as Claude
Desktop, Claude Code, Cursor or Zed.

**[Handbook](https://osauer.dev/canary/docs/)** · [Install](docs/docs/start/install.md) · [Broker reporting](docs/docs/start/reporting.md) · [First session](docs/docs/start/first-session.md) · [MCP hosts](docs/docs/start/hosts.md) · [CLI reference](docs/docs/reference/cli.md) · [MCP tools](docs/docs/reference/mcp-tools.md) · [Interactive Brokers MCP server](https://osauer.dev/canary/interactive-brokers-mcp-server/) · [Canary vs IBKR MCP](https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/) · [Go TWS API library](https://osauer.dev/canary/go-interactive-brokers-tws-api/) · [`llms.txt`](https://osauer.dev/canary/llms.txt) · [Troubleshooting](docs/docs/start/troubleshooting.md)

![Canary daily brief terminal output showing portfolio risk status, policy adherence, mandate budget, market regime, breadth, and dealer gamma](docs/screens/cli-brief.webp)

## Canary vs IBKR's official MCP connector

Both let an AI assistant read your Interactive Brokers account, and you can use
both side by side.

| | IBKR's official connector | Canary |
|---|---|---|
| Where it runs | Hosted on IBKR's servers (remote MCP) | Local daemon on your machine beside IB Gateway or TWS (stdio MCP) |
| Order authority in MCP | Drafts orders for you to submit at IBKR. In its separate Autonomous Trading mode, for eligible accounts, places orders itself with cash you set aside for it | Stages a simple order in TWS for you to transmit there. No MCP tool transmits, changes or cancels an order in any build |
| Continuous risk checks | Not listed | Every position checked every minute against your limits |
| Evidence & statements | Live balances, positions, quotes, orders | Adds source & age on every figure, Flex reconciliation, FX, lending fees, Edge, regime & breadth |
| Surfaces | Browser, phone & remote MCP clients | Same local figures across MCP, `--json` CLI, paired phone app & Go client |

Full comparison: [Canary vs IBKR's official MCP connector and community wrappers](https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/) ([Markdown table for agents](https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/comparison.md)).

## Install

You need IB Gateway 10.37 or newer, or TWS, with API socket access enabled;
an IBKR Pro account; and macOS or Linux on arm64 or amd64. Paper and live
accounts both work. There is no Windows build; use WSL.

The installer puts one signed binary in `~/.local/bin` (or install via Homebrew):

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
# or: brew install osauer/tap/canary
canary status    # which Gateway and account Canary reached
canary brief     # what changed and what needs attention
```

The [install guide](docs/docs/start/install.md) shows how to read the script
first and covers the other installation paths.

**Claude Desktop.** Download
[`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb),
open it with Claude Desktop, then quit and relaunch Claude.

**Claude Code.** Install the binary above, then add the plugin:

```sh
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

Or register the MCP server directly without the plugin:
`claude mcp add canary -- /ABSOLUTE/PATH/TO/canary mcp`.

**Any other MCP host.** With Node 20 or newer, the `npx` launcher downloads the
standard binary, checks its release signature and keeps it for next time
(macOS, Linux and WSL):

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

Or install the binary above and point the host at its absolute path, which
`which canary` prints:

```json
{
  "mcpServers": {
    "canary": {
      "command": "/ABSOLUTE/PATH/TO/canary",
      "args": ["mcp"]
    }
  }
}
```

Ask plain questions, for example: "What needs attention today, and which data
is missing or stale?" In a terminal, every data command takes `--json`;
`canary status` explains connection problems and `canary data health` names
missing or stale data. For the phone app, run `canary app`, then
`canary app pair`, and scan the QR code.

If Canary is useful on your desk, starring [osauer/canary](https://github.com/osauer/canary) helps other IBKR developers find it.

**Broker statements.** Live positions, balances and rules read IB Gateway
directly. Reconciliation, statement performance, Canary Edge, FX attribution
and broker cash rates read an IBKR Activity Flex Query. Run
`canary setup reporting` (or ask Claude to set up Canary broker reporting) to open
a local setup page in your browser on `127.0.0.1` that walks through the IBKR
steps, checks your Query ID and token against IBKR, and saves them privately on
your machine. [Set up broker reporting](docs/docs/start/reporting.md) has the
full steps and the terminal fallback.

## Safety

Canary comes in two builds. The standard binary reads, and has no compiled
path that sends an order to the market. It can stage a limit order for a
stock, an ETF or a single option contract in TWS, where the order waits until
you press Transmit. The installer, the updater, the `npx` launcher and the
MCP Bundle never install the trading binary.

The trading binary is a separate download. It sends an order you confirmed.
It sends an order without a per-order confirmation only under an authority you set up
yourself: a category you listed in your policy file, or an order you signed
in advance, and in both cases only after you confirmed that authority on a
paired device. The policy lists ship empty and nothing ships armed. It also
shrinks or cancels a stop it placed itself when the position falls below the
stop.

Every order is pinned to one account, client ID and mode. It consumes a
preview token for that exact draft, is journaled with its origin before it is
sent, and passes the risk policy's order limits, the mandate gate and the
freeze. The daemon checks every order at preview, at admission and at the
final send.

An agent trades only through the gated CLI. The MCP server has no tool that
sends, changes or cancels an order in any build; it can stage one in TWS for
you to transmit there, within two caps in your risk policy. [Gated orders](docs/docs/operate/orders.md) has
the detail, and [SECURITY.md](SECURITY.md) covers the threat model and signed
releases.

## Privacy

Canary has no telemetry and does not send account IDs, balances, quantities or
P/L to the maintainer. [PRIVACY.md](PRIVACY.md) is the data map: every
outbound connection and what it carries.

## Other brokers and the Go library

**moomoo and Futu, experimental.** With `kind = "opend"` under `[broker]` in
`~/.config/ibkr/config.toml`, Canary reads a Futu or moomoo account through
OpenD, Futu's local gateway. It cannot place, change or cancel orders there:
it refuses the request and sends nothing to the broker. Its exposure figures
and limit checks count stocks and ETFs only, so they do not cover the whole
account. This support has been tested only against a stand-in for OpenD, so
check what Canary shows against your broker.
[Canary with moomoo and Futu](docs/docs/start/moomoo-opend.md) has the details.

**Go.** The module `github.com/osauer/canary/v4` holds the daemon's Go client,
`pkg/canary`, and `pkg/ibkr`, a clean-room library for the TWS wire protocol that carries no
policy, authorisation or journal (plus `pkg/ibkr/twssim`, a loopback TWS
simulator for tests). Use the module version that matches your daemon (v3.38.0
or later): a newer client can send fields an older daemon refuses. See the
[Go TWS API guide](https://osauer.dev/canary/go-interactive-brokers-tws-api/)
and [`pkg.go.dev`](https://pkg.go.dev/github.com/osauer/canary/v4/pkg/ibkr).
The API reference is on
[pkg.go.dev](https://pkg.go.dev/github.com/osauer/canary/v4/pkg/ibkr).

## Project and legal

[Releases and support](docs/docs/reference/releases.md) ·
[Contributing](CONTRIBUTING.md) · [Changelog](CHANGELOG.md)

Canary is an independent third-party client for Interactive Brokers' publicly
documented TWS API. It is not built, endorsed, sponsored, or supported by
Interactive Brokers Group, Inc. or its affiliates. `pkg/ibkr` redistributes no
Interactive Brokers code, libraries, jars, or market data. Canary's OpenD client
is likewise independent and is not built, endorsed, sponsored, or supported by
Futu or its affiliates; `pkg/futu` includes protocol definitions from Futu's
public client under the Apache License 2.0, as
[its notice](pkg/futu/internal/pb/proto/NOTICE) sets out. Nothing here is
investment advice.

Canary is a private project of Oliver Sauer.

MIT. See [LICENSE](LICENSE).
