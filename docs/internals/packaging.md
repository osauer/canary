# Packaging and distribution

Updated: 2026-12-20 10:33 CET

Canary distributes across three artefacts: standalone platform tarballs, the
Claude Code marketplace plugin, and the Claude Desktop `.mcpb` bundle. Every
channel requires local Interactive Brokers (IBKR) IB Gateway 10.37+ or Trader
Workstation (TWS) on an IBKR Pro account (macOS or Linux; WSL on Windows). All
three expose the identical Model Context Protocol (MCP) surface: no resources,
no policy writes and no order-transmission tools, offering reads plus local
Flex setup and untransmitted TWS draft staging
([Staged orders](../operate/orders.md#staged-orders),
[PRIVACY.md](https://github.com/osauer/canary/blob/main/PRIVACY.md),
[SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md)).

## Claude Code plugin (`claude-plugin/`)

`claude-plugin/` is the single source directory for both the self-hosted
marketplace (`.claude-plugin/marketplace.json`) and Anthropic's plugin
directory (no symlinks permitted, enforced by `make plugin-listing-check`):

- `claude-plugin/.claude-plugin/plugin.json` & `README.md`: plugin manifest and
  directory listing copy (`examples/canary.settings.json` provides an optional
  allow/deny template).
- `claude-plugin/.mcp.json` -> `scripts/canary-mcp.sh`: locates an already
  installed `canary` binary and execs `canary mcp` without downloading binaries.
- `claude-plugin/skills/canary/SKILL.md`: read-first assistant workflow.
- `claude-plugin/hooks/hooks.json`: session-start version check and
  `PreToolUse` shell gate blocking broker writes unless `canary trading status`
  is ready.

## Claude Desktop bundle (`.mcpb`)

`scripts/build-mcpb.sh` packages standard `darwin` and `linux` binaries (no
Windows support) into `canary-vX.Y.Z.mcpb` and `canary.mcpb`:

- Both `.mcpb` files are covered by the release's signed `SHA256SUMS`, though
  the `.mcpb` archive itself is not code-signed unless
  `mcpb verify dist/canary-vX.Y.Z.mcpb` passes (strict signature-enforcing
  Claude Desktop setups reject unsigned bundles).
- Release automation stamps `dist/server.json` (`registryType: "mcpb"`,
  `fileSha256`) for the MCP Registry (separate from Anthropic's Claude
  Connectors Directory review; `glama.json` identifies the Glama listing).

## Standard vs trading tarballs

Standard binaries (`canary settings` -> `stable`) compile out broker order
transmission. The opt-in trading binary (`experimental-trading`, provided as-is
and excluded from MCP marketplaces) ships only in separate
`canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` archives:

- `scripts/build-release-target.sh` enforces that trading tarballs carry
  `TRADING-WARNING.md` (linking `SECURITY.md` and [orders](../operate/orders.md)
  at that tag) and standard tarballs omit it.
- `canary update` matches standard archive names only, never installing or
  overwriting a trading binary.
- `examples/config.toml.trading` stays in the repository only and remains inert
  until copied into `~/.config/ibkr/config.toml` with verified pins and
  restarted.
