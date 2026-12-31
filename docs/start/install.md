# Install and first run

Updated: 2026-12-30 09:30 CET

`canary` ships as a single local binary combining the terminal CLI, the stdio
Model Context Protocol (MCP) server for AI assistants, and the background
daemon that holds the Interactive Brokers (IBKR) socket. Nothing is hosted.

## Before you start

- Run IB Gateway 10.37+ or Trader Workstation (TWS), logged in to a paper or
  live IBKR Pro account (IBKR Lite omits TWS API access; any IBKR entity works,
  see [Hong Kong and Singapore accounts](ibkr-hong-kong-singapore.md)).
- Enable API socket access in Global Configuration -> API -> Settings
  (`Enable ActiveX and Socket Clients` in TWS). Without it, the port accepts
  TCP connections and never completes the handshake.
- Run on macOS or Linux (`arm64` or `amd64`), or inside WSL on Windows.
- Run Canary on the same machine as the gateway, or set `[gateway].host` in
  `~/.config/ibkr/config.toml`.

## Pick an install path

| Path | How | When to use it |
| --- | --- | --- |
| Shell installer | Download, inspect and run `install.sh` (below) | One binary in `~/.local/bin` for the terminal and every MCP host, verified via `gpg` against PGP-signed checksums. |
| Homebrew | `brew install osauer/tap/canary` | macOS or Linux CLI managed by Homebrew; verifies the formula SHA-256. |
| Claude Desktop extension | Open [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb) in Claude Desktop | Claude Desktop without a terminal, or on Ubuntu/Debian Linux (beta). Embeds a static binary without auto-update ([setup and updates](hosts.md#without-a-terminal)); verify against signed `SHA256SUMS` first. |
| `npx` (MCP hosts) | `npx -y @osauer/canary-mcp` | Stdio MCP hosts with Node 20+; verifies Ed25519-signed checksums and caches the standard binary on macOS, Linux and WSL. |
| Release tarball | Download `canary-vX.Y.Z-<os>-<arch>.tar.gz` from [latest releases](https://github.com/osauer/canary/releases/latest) | Manual PGP or SHA-256 verification ([Verifying a download](../reference/releases.md#verifying-a-download)). |
| Go source build | `go install github.com/osauer/canary/v5/cmd/canary@latest` | Local source build (unsigned; standard build only). |

None of these paths installs `canary-trading`. On macOS with Claude Desktop,
install via Homebrew or `install.sh` and run `canary setup claude-desktop` so
Claude tracks your CLI updates ([Connect an MCP host](hosts.md#claude-desktop)).

To inspect and run the shell installer (requires `gpg`, verifies signing key
`D98426D48FED85EFA33904694D922A4F922B7D7D`, and installs into `~/.local/bin` or
`$CANARY_INSTALL_DIR`):

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh -o install.sh
less install.sh
sh install.sh
```

Open a new shell if `~/.local/bin` was added to `PATH`. `canary --help` lists
every command.

## Check it worked: `canary status`

If you installed only `canary.mcpb`, ask Claude for Canary's status; the bundle
does not put `canary` on `PATH`. Otherwise run:

```sh
canary status
```

With no config file, Canary probes `127.0.0.1` ports `4001` (Gateway live),
`4002` (Gateway paper), `7496` (TWS live) and `7497` (TWS paper) in order,
connects to the first listener as API client `15`, and reads the session:

```text
Canary  READY
Trading        disabled

Broker
  Session            DU0000000 (PAPER) via 127.0.0.1:4002, client 15
  Market data        Live
  Gateway setup      as expected · read 09:02
  Broker statements  Not set up · run canary setup reporting

Trading
  Executions     other-client fills not yet observed · required TWS Master API
                 client ID: 15

Canary
  Version        v5.2.0, up 30m42s
  Services       all 3 ready
  Data health    12 of 12 sources current
```

- Verdict line: `READY`, `STARTING`, `ATTENTION` or `OFFLINE` (exits `1` when
  disconnected; `Reason` names the fault, see
  [Troubleshooting](troubleshooting.md)).
- `Trading`: `disabled` in standard builds and whenever `[trading].mode` is
  unset ([Gated orders and the trading build](../operate/orders.md)).
- `Session` and `Gateway setup`: verify the account ID and mode. Any mismatched
  TWS or Gateway API setting is named verbatim; Canary never alters broker
  settings.
- `Executions`: TWS reports manual and other-client fills only when Global
  Configuration -> API -> Settings -> `Master API client ID` equals Canary's
  client ID (`15` by default). Reads `all clients (proven HH:MM)` after the
  first observed fill.
- `Market access`: appears when IBKR returns code 354 for an unsubscribed
  instrument.
- `Broker statements`: reads `Not set up · run canary setup reporting` until
  you configure IBKR Activity Flex statements ([Set up broker reporting](reporting.md)).

Add `--details` for broker API settings and port pin status (`discovered` vs
`pinned`), or `--json` for scripts.

## First-hour behaviour and local paths

- On-demand daemon: the first broker command starts one daemon shared by the
  CLI and all MCP hosts. It exits after 15 idle minutes
  (`[daemon].idle_timeout`).
- `launchd` on macOS: the first `canary restart` or `canary update` registers
  `com.osauer.canary-daemon` to survive parent exits and start at login.
  `canary stop` keeps it stopped until `canary restart`; remove the agent with
  `canary stop` then `canary daemon --remove-agent`.
- Initial S&P 500 breadth build: takes roughly 75 minutes on first run due to
  IBKR historical-bar pacing (`breadth:computing` in `canary status`); daily
  refreshes thereafter are brief.

| Path | Contents |
| --- | --- |
| `~/.local/bin/canary` | Installed CLI, daemon and MCP binary |
| `~/.config/ibkr/config.toml` | Optional configuration ([reference](../reference/config.md)) |
| `~/.config/ibkr/policies/` | Policy TOML files written from defaults on first start and never overwritten on update ([Trading policy](../understand/policy.md#policy-files-canary-writes-for-you)) |
| `~/.local/state/ibkr/daemon.db` | SQLite runtime authority and evidence store |
| `~/.local/state/ibkr/ibkr-daemon.log` | Daemon log |

`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `XDG_CACHE_HOME` relocate those roots,
and `CANARY_*` environment variables relocate single paths
([configuration reference](../reference/config.md)).

## Next

1. [Set up broker reporting](reporting.md) for reconciliation, statement equity, FX attribution and Canary Edge.
2. [Connect an MCP host](hosts.md) for Claude Desktop, Claude Code, Cursor or Zed.
3. [Your first session](first-session.md) for a tour of the read commands.
4. [Gated orders and the trading build](../operate/orders.md) for staging and order-execution boundaries.
