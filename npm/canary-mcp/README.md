# `@osauer/canary-mcp`

Zero-dependency, Ed25519-verified stdio MCP launcher for [Canary](https://github.com/osauer/canary) (local Interactive Brokers / IBKR MCP server, risk-desk CLI, and daemon).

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

Monitor profile (low-token `canary_brief` and `canary_status` only):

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

Both `npx -y @osauer/canary-mcp --profile monitor` and `npx -y @osauer/canary-mcp mcp --profile monitor` execute `canary mcp --profile monitor`. The wrapper always pins execution to `canary mcp` so no unrelated CLI subcommand can be invoked.

## Security & Verification

- **Standard binary only:** always downloads `canary-vX.Y.Z-<os>-<arch>.tar.gz` (never `canary-trading`).
- **Pinned Ed25519 verification:** verifies `SHA256SUMS.ed25519` over `SHA256SUMS` against Canary's embedded Ed25519 public key before trusting checksums.
- **SHA-256 verification before extraction:** checks the archive digest against the verified `SHA256SUMS`, then extracts only `canary` with strict path and entry-type validation (no symlinks, no path traversal).
- **Atomic verified cache:** caches in `$XDG_CACHE_HOME/canary-npm/vX.Y.Z/<target>/` (or `~/.cache/canary-npm/vX.Y.Z/<target>/`) and re-verifies the Ed25519 signature, manifest, and binary SHA-256 on every cache hit.
- **Stdio clean:** `stdout` carries only JSON-RPC MCP traffic from `canary mcp`. First-run download notices and errors go strictly to `stderr`; cache hits produce zero wrapper output.

## Requirements

- **Node.js >= 20**
- **macOS (`darwin-arm64`, `darwin-amd64`) or Linux (`linux-arm64`, `linux-amd64`)**
- On Windows, run inside **WSL2** (native `win32` fails closed because the Canary daemon uses Unix-only primitives).
- Local IB Gateway 10.37+ or TWS with API socket access enabled.
