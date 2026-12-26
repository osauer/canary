# `@osauer/canary-mcp`

Starts the MCP server of [Canary](https://github.com/osauer/canary) from an AI assistant's configuration, with no separate install. Canary connects an assistant to an Interactive Brokers (IBKR) account through IB Gateway or TWS on your own machine. This launcher downloads Canary's standard binary, checks its release signature, and runs it. That binary reads the account and can stage an order in TWS for you to transmit there; it cannot send one ([Safety](https://github.com/osauer/canary#safety)).

## Usage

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

For scheduled checks that should use few tokens, this entry offers only `canary_brief` and `canary_status`:

```json
{
  "mcpServers": {
    "canary-monitor": {
      "command": "npx",
      "args": ["-y", "@osauer/canary-mcp", "--profile", "monitor"]
    }
  }
}
```

`--profile desk` sits between the two: 14 read-only tools for daily questions about the account, positions, market, rules, stress, open orders and proposals. Without `--profile` the assistant gets every tool.

The launcher runs only `canary mcp`. A leading `mcp` argument is accepted and ignored.

## Security & Verification

- **Standard binary only:** always downloads `canary-vX.Y.Z-<os>-<arch>.tar.gz` (never `canary-trading`).
- **Pinned Ed25519 verification:** verifies `SHA256SUMS.ed25519` over `SHA256SUMS` against Canary's embedded Ed25519 public key before trusting checksums.
- **SHA-256 verification before extraction:** checks the archive digest against the verified `SHA256SUMS`, then extracts only `canary` with strict path and entry-type validation (no symlinks, no path traversal).
- **Cache:** caches in `$XDG_CACHE_HOME/canary-npm/vX.Y.Z/<target>/` (or `~/.cache/canary-npm/vX.Y.Z/<target>/`) and re-checks the Ed25519 signature, manifest, and binary SHA-256 on every cache hit. That catches a corrupted cache; it does not protect against someone who can write to your cache directory, so keep it private to your user.
- **The launcher itself comes from npm.** The signature check proves the binary matches the key inside the launcher. To review what runs, pin a version, for example `@osauer/canary-mcp@X.Y.Z`.
- **Stdio clean:** `stdout` carries only JSON-RPC MCP traffic from `canary mcp`. First-run download notices and errors go strictly to `stderr`; cache hits produce zero wrapper output.

## Requirements

- **Node.js >= 20**
- **macOS (`darwin-arm64`, `darwin-amd64`) or Linux (`linux-arm64`, `linux-amd64`)**
- On Windows, run it inside WSL (Windows Subsystem for Linux); outside it the launcher stops with an error.
- Local IB Gateway 10.37+ or TWS with API socket access enabled.
