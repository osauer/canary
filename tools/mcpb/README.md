# MCP bundle release tool

A private npm project that locks `@anthropic-ai/mcpb` at 2.1.2, with its
transitive dependencies and integrity hashes in `package-lock.json`. It is a
release build tool, separate from the product and the browser tests.

- `scripts/build-mcpb.sh` resolves this directory relative to itself, runs
  `npm ci --include=dev --ignore-scripts --no-audit --no-fund --dry-run=false`
  and invokes only this installation's `node_modules/.bin/mcpb`. The release
  tag checkout therefore owns both the script and its tooling lock.
- A failed install or a missing binary stops assembly. There is no global, npx
  or environment-selected fallback.
- Lifecycle scripts are disabled. Optional signing uses `MCPB_SIGN_CERT`,
  `MCPB_SIGN_KEY` and `MCPB_SIGN_INTERMEDIATE`.
- Updating the tool is a deliberate edit to this manifest, a regenerated
  lockfile and both test modes.
- The `tmp` override patches GHSA-ph9p-34f9-6g65 and GHSA-52f5-9888-hmc6. MCPB
  2.1.2 reaches `tmp` only through `external-editor`, which has no patched
  release in its range. Drop the override when MCPB stops depending on it.

`make check` runs the offline fixture test through `release-packaging-check`.
To exercise a fresh locked install, unsigned packaging and rejection of an
untrusted signature:

```sh
bash scripts/build-mcpb_test.sh --real
```

That smoke downloads the locked npm packages into a disposable checkout. It
builds no Canary, uses no release credentials, publishes nothing and contacts
no broker. It does not prove trusted release signing.
