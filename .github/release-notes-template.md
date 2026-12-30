**Canary — portfolio, risk and order tools for Interactive Brokers**

Canary runs locally with TWS or IB Gateway, providing portfolio monitoring, market analysis, risk checks, performance review and order management. Order submission requires the trading build and its approval checks. Standard downloads transmit no orders, and no MCP tool transmits, changes or cancels one; the MCP server can stage an order in TWS for you to transmit there.

## New in __VERSION__

__HIGHLIGHTS__

## Install

For the standard CLI and local MCP server, which send no orders:

~~~sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
~~~

For Claude Desktop on macOS, install the command line above and run `canary setup claude-desktop`, then quit Claude with Command-Q and reopen it. Without a terminal, or on Linux (where Claude Desktop is in beta, for Ubuntu and Debian), download `canary.mcpb` from the assets below, open it with Claude Desktop, then quit and reopen Claude. This extension contains its own copy of Canary and does not update itself. The file is not code-signed; you can [check it](https://github.com/osauer/canary/blob/__VERSION__/docs/reference/releases.md#verifying-a-download) against the signed `SHA256SUMS` below. It does not run in Claude Desktop on Windows.

For order submission, choose a `canary-trading-__VERSION__-*` archive and follow the [trading guide](https://github.com/osauer/canary/blob/__VERSION__/docs/operate/orders.md) and [security guidance](https://github.com/osauer/canary/blob/__VERSION__/SECURITY.md).

Requires a local TWS or IB Gateway session on macOS, Linux or Windows through WSL. See the [installation guide](https://github.com/osauer/canary/blob/__VERSION__/docs/start/install.md) for setup and other MCP clients. The signatures cover `SHA256SUMS`, which lists every archive and `.mcpb` file of this release.

__GO_INSTALL__

## Detailed changes
